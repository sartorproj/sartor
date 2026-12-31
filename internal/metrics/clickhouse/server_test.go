/*
Copyright 2025.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package clickhouse

import (
	"bytes"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"io"
	"maps"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// The tests run the queries on a real ClickHouse server started from the
// binary in SARTOR_CLICKHOUSE_BIN, bin/clickhouse (make clickhouse) or PATH.
// Without one they are skipped, unless SARTOR_REQUIRE_CLICKHOUSE is set.
const (
	binEnv     = "SARTOR_CLICKHOUSE_BIN"
	requireEnv = "SARTOR_REQUIRE_CLICKHOUSE"
)

// server is the ClickHouse server shared by the package's tests.
var server struct {
	once sync.Once
	url  string
	err  error
	stop func()
}

var databases atomic.Int32

func TestMain(m *testing.M) {
	code := m.Run()
	if server.stop != nil {
		server.stop()
	}
	os.Exit(code)
}

func clickHouseBinary() string {
	if bin := os.Getenv(binEnv); bin != "" {
		return bin
	}
	if bin, err := filepath.Abs("../../../bin/clickhouse"); err == nil {
		if _, err := os.Stat(bin); err == nil {
			return bin
		}
	}
	bin, _ := exec.LookPath("clickhouse")
	return bin
}

func serverURL(t testing.TB) string {
	t.Helper()
	bin := clickHouseBinary()
	if bin == "" {
		if os.Getenv(requireEnv) != "" {
			t.Fatalf("no ClickHouse binary: run make clickhouse or set %s", binEnv)
		}
		t.Skipf("no ClickHouse binary: run make clickhouse or set %s", binEnv)
	}
	server.once.Do(func() { server.url, server.stop, server.err = startServer(bin) })
	require.NoError(t, server.err)
	return server.url
}

// serverConfig is a server that keeps its data in a directory and lets the
// default user create others.
const serverConfig = `<clickhouse>
	<path>%[1]s/data/</path>
	<tmp_path>%[1]s/tmp/</tmp_path>
	<user_files_path>%[1]s/files/</user_files_path>
	<format_schema_path>%[1]s/schemas/</format_schema_path>
	<listen_host>127.0.0.1</listen_host>
	<http_port>%[2]d</http_port>
	<tcp_port>%[3]d</tcp_port>
	<remote_servers><cluster><shard><replica>
		<host>127.0.0.1</host><port>%[3]d</port>
	</replica></shard></cluster></remote_servers>
	<mark_cache_size>67108864</mark_cache_size>
	<logger><level>error</level><console>1</console></logger>
	<user_directories>
		<users_xml><path>config.xml</path></users_xml>
		<local_directory><path>%[1]s/access/</path></local_directory>
	</user_directories>
	<profiles><default/></profiles>
	<quotas><default/></quotas>
	<users><default>
		<password/>
		<networks><ip>127.0.0.1</ip></networks>
		<profile>default</profile>
		<quota>default</quota>
		<access_management>1</access_management>
	</default></users>
</clickhouse>`

func startServer(bin string) (string, func(), error) {
	dir, err := os.MkdirTemp("", "sartor-clickhouse-")
	if err != nil {
		return "", nil, err
	}
	for _, sub := range []string{"data", "tmp", "files", "schemas", "access"} {
		if err := os.Mkdir(filepath.Join(dir, sub), 0o755); err != nil {
			return "", nil, err
		}
	}
	var ports [2]int
	for i := range ports {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			return "", nil, err
		}
		defer func() { _ = l.Close() }()
		ports[i] = l.Addr().(*net.TCPAddr).Port
		_ = l.Close()
	}
	config := filepath.Join(dir, "config.xml")
	if err := os.WriteFile(config, fmt.Appendf(nil, serverConfig, dir, ports[0], ports[1]), 0o600); err != nil {
		return "", nil, err
	}
	logs := &bytes.Buffer{}
	cmd := exec.Command(bin, "server", "--config-file="+config)
	cmd.Dir = dir
	cmd.Stdout, cmd.Stderr = logs, logs
	if err := cmd.Start(); err != nil {
		return "", nil, err
	}
	exited := make(chan struct{})
	go func() { _ = cmd.Wait(); close(exited) }()
	stop := func() {
		_ = cmd.Process.Kill()
		<-exited
		_ = os.RemoveAll(dir)
	}

	addr := fmt.Sprintf("http://127.0.0.1:%d", ports[0])
	for deadline := time.Now().Add(time.Minute); time.Now().Before(deadline); {
		select {
		case <-exited:
			_ = os.RemoveAll(dir)
			return "", nil, fmt.Errorf("ClickHouse exited: %s", logs)
		case <-time.After(100 * time.Millisecond):
		}
		if resp, err := http.Get(addr + "/ping"); err == nil {
			_ = resp.Body.Close()
			return addr, stop, nil
		}
	}
	stop()
	return "", nil, fmt.Errorf("ClickHouse did not start: %s", logs)
}

// execSQL runs a statement as the default user and returns its output.
func execSQL(t testing.TB, query string, body io.Reader) string {
	t.Helper()
	resp, err := http.Post(serverURL(t)+"/?query="+url.QueryEscape(query), "text/plain", body)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	out, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode, "%s: %s", query, out)
	return string(out)
}

// schema creates the gauge and sum tables in a database.
type schema struct {
	name   string
	create func(t testing.TB, database string)
}

func readDDL(t testing.TB, file string) string {
	t.Helper()
	ddl, err := os.ReadFile(filepath.Join("testdata", file))
	require.NoError(t, err)
	return string(ddl)
}

func createOTelCol(timeType string) func(testing.TB, string) {
	return func(t testing.TB, database string) {
		for kind, table := range map[string]string{"gauge": defaultGaugeTable, "sum": defaultSumTable} {
			ddl := fmt.Sprintf(readDDL(t, "otelcol/metrics_"+kind+"_table.sql"), database, table, "", "MergeTree()", "")
			ddl = strings.ReplaceAll(ddl, "TimeUnix DateTime CODEC", "TimeUnix "+timeType+" CODEC")
			execSQL(t, ddl, nil)
		}
	}
}

var schemas = []schema{
	{"otelcol", createOTelCol("DateTime")},
	// Older exporters stored nanoseconds.
	{"otelcol DateTime64", createOTelCol("DateTime64(9)")},
	{"clickstack", func(t testing.TB, database string) {
		for _, kind := range []string{"gauge", "sum"} {
			ddl := readDDL(t, "clickstack/metrics_"+kind+"_table.sql")
			ddl = strings.NewReplacer("${DATABASE}", database, "${METRICS_TTL}", "toIntervalDay(3650)").Replace(ddl)
			execSQL(t, ddl, nil)
		}
	}},
	signoz,
}

var signoz = schema{PresetSigNoz, func(t testing.TB, database string) {
	for _, table := range []string{"samples", "time_series"} {
		execSQL(t, fmt.Sprintf(readDDL(t, "signoz/"+table+".sql"), database), nil)
		execSQL(t, fmt.Sprintf("CREATE TABLE %[1]s.distributed_%[2]s_v4 AS %[1]s.%[2]s_v4 ENGINE = Distributed(cluster, %[1]s, %[2]s_v4, fingerprint)", database, table), nil)
	}
}}

// schemaOf is a schema the preset can read.
func schemaOf(preset string) schema {
	if preset == PresetSigNoz {
		return signoz
	}
	return schemas[0]
}

// newDatabase returns the name of a new database with the metrics tables.
func newDatabase(t testing.TB, s schema) string {
	t.Helper()
	database := fmt.Sprintf("test_%d", databases.Add(1))
	if s.name == signoz.name {
		database += signozSuffix
	}
	execSQL(t, "CREATE DATABASE "+database, nil)
	t.Cleanup(func() { execSQL(t, "DROP DATABASE "+database, nil) })
	s.create(t, database)
	return database
}

type attrs map[string]string

// with returns a copy of a with more attributes.
func (a attrs) with(more attrs) attrs {
	out := attrs{}
	maps.Copy(out, a)
	maps.Copy(out, more)
	return out
}

// sample is a data point. Those with a temporality go to the sum table.
type sample struct {
	metric      string
	resource    attrs
	attributes  attrs
	at          time.Time
	value       float64 // NaN ends the series
	temporality int
}

const (
	delta      = 1
	cumulative = 2
)

// signozSuffix ends the names of databases with the tables of SigNoz.
const signozSuffix = "_signoz"

// unordered marshals attributes in any order, as SigNoz's collector stores them.
type unordered attrs

func (a unordered) MarshalJSON() ([]byte, error) {
	var pairs []string
	for k, v := range a {
		pair, err := json.Marshal(attrs{k: v})
		if err != nil {
			return nil, err
		}
		pairs = append(pairs, strings.Trim(string(pair), "{}"))
	}
	return []byte("{" + strings.Join(pairs, ",") + "}"), nil
}

func insertSigNoz(t testing.TB, database string, samples []sample) {
	t.Helper()
	var points, series bytes.Buffer
	seen := map[string]bool{}
	for _, s := range samples {
		hash := fnv.New64a()
		_, _ = fmt.Fprint(hash, s.metric, s.resource, s.attributes, s.temporality)
		row := map[string]any{
			"metric_name": s.metric, "fingerprint": hash.Sum64(), "temporality": map[int]string{0: "Unspecified", delta: "Delta", cumulative: "Cumulative"}[s.temporality],
			"unix_milli": s.at.UnixMilli(), "value": s.value,
		}
		if math.IsNaN(s.value) {
			row["value"], row["flags"] = 0, 1
		}
		require.NoError(t, json.NewEncoder(&points).Encode(row))
		delete(row, "value")
		delete(row, "flags")
		row["unix_milli"] = s.at.Truncate(time.Hour).UnixMilli()
		row["resource_attrs"], row["attrs"] = unordered(s.resource), unordered(s.attributes)
		if key := fmt.Sprint(row["fingerprint"], row["unix_milli"]); !seen[key] {
			seen[key] = true
			require.NoError(t, json.NewEncoder(&series).Encode(row))
		}
	}
	execSQL(t, "INSERT INTO "+database+".samples_v4 FORMAT JSONEachRow", &points)
	execSQL(t, "INSERT INTO "+database+".time_series_v4 FORMAT JSONEachRow", &series)
}

func insert(t testing.TB, database string, samples []sample) {
	t.Helper()
	if strings.HasSuffix(database, signozSuffix) {
		insertSigNoz(t, database, samples)
		return
	}
	var gauge, sum bytes.Buffer
	for _, s := range samples {
		row := map[string]any{
			"MetricName": s.metric, "ResourceAttributes": s.resource, "Attributes": s.attributes,
			"TimeUnix": s.at.UTC().Format(time.RFC3339), "Value": s.value,
		}
		if s.attributes == nil {
			row["Attributes"] = attrs{}
		}
		if math.IsNaN(s.value) {
			row["Value"], row["Flags"] = 0, 1
		}
		out := &gauge
		if s.temporality != 0 {
			row["AggregationTemporality"], row["IsMonotonic"] = s.temporality, true
			out = &sum
		}
		require.NoError(t, json.NewEncoder(out).Encode(row))
	}
	for table, rows := range map[string]*bytes.Buffer{defaultGaugeTable: &gauge, defaultSumTable: &sum} {
		if rows.Len() > 0 {
			execSQL(t, "INSERT INTO "+database+"."+table+" SETTINGS date_time_input_format = 'best_effort' FORMAT JSONEachRow", rows)
		}
	}
}

// testNow is the clock of test clients: 12:03:20 UTC, off every step.
var testNow = time.Date(2026, 3, 10, 12, 3, 20, 0, time.UTC)

func newTestClient(t testing.TB, cfg Config) *Client {
	t.Helper()
	if cfg.URL == "" {
		cfg.URL = serverURL(t)
	}
	c, err := NewClient(cfg)
	require.NoError(t, err)
	c.now = func() time.Time { return testNow }
	if cfg.URL == serverURL(t) {
		direct := *c
		c.remote = bothWays{t, &direct, cfg}
	}
	return c
}

// everyScrape calls f every 30 seconds over the window before testNow.
func everyScrape(window time.Duration, f func(at time.Time, seconds float64)) {
	start := testNow.Add(-window)
	for at := start; !at.After(testNow); at = at.Add(30 * time.Second) {
		f(at, at.Sub(start).Seconds())
	}
}

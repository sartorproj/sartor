package datadog

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/integration/integrationtest"
)

// Invented values for messages with several lines.
const (
	multilineSecret = "Zq7unlikely9Kw3"
	multilineBusy   = "a\x1b[1mb\x1b[2mc\x1b[3md\x1b[4me\x1b[5mf" // too many colours in a word
	multilineBody   = "MIIEowIBAAKCAQEAq7Zk3LmPx9Qw2Er5Ty8Ui1Op4As6Df0Gh3Jk5Lz7Xc9Vb"
	multilineEnd    = "q7Zk3LmPx9Qw2Er5==" // the last line of a key, which is short
)

// multilineKey is a private key with before and after around each of its lines, and some
// of the lines replaced.
func multilineKey(before, after string, replaced map[int]string) []string {
	const kind = "RSA PRIVATE " + "KEY-----"
	lines := []string{"-----BEGIN " + kind, multilineBody, multilineBody, multilineBody, multilineEnd, "-----END " + kind}
	for n := range lines {
		if with, ok := replaced[n]; ok {
			lines[n] = with
			continue
		}
		lines[n] = before + lines[n] + after
	}
	return lines
}

// logsOf returns what is shown of each message, or "" for one that isn't there.
func logsOf(t *testing.T, messages ...string) []string {
	t.Helper()
	at := integrationtest.Now.Add(-time.Minute)
	f := newFakeDatadog(t)
	i, _ := newLogs(t, f, nil)
	for n, message := range messages {
		f.logs = append(f.logs, fakeLog{at: at.Add(time.Duration(n) * time.Millisecond), message: message, tags: logTags("web-1", tagCluster+":one")})
	}
	got, err := i.Logs(t.Context(), logQuery())
	require.NoError(t, err)
	out := make([]string, len(messages))
	for _, line := range got.Lines {
		out[line.Time.Sub(at.UTC())/time.Millisecond] = line.Text
	}
	return out
}

func TestLogs_MultilineSecrets(t *testing.T) {
	const s, esc = multilineSecret, "\x1b"
	begin := multilineKey("", "", nil)[0]
	join := func(lines []string) string { return strings.Join(lines, "\n") }
	for name, message := range map[string]string{
		// These were open at 51fd1e37, as the line with the name was replaced.
		"unclear line with the name":       multilineBusy + " password:\n  " + s,
		"unclear name":                     "x\npassword" + multilineBusy + ":\n" + s,
		"ESC takes a letter of the name":   esc + "password:\n" + s,
		"ESC takes another letter":         esc + "Mup password:\n" + s,
		"NUL before the name":              "x\x00 password:\n" + s,
		"unclear name of a pair":           "name: DB_PASSWORD " + multilineBusy + "\nvalue: " + s,
		"unclear line before the value":    "password:\n" + multilineBusy + "\n" + s,
		"name in an unfinished title":      esc + "]0;title password:\n" + s,
		"blank line before the value":      esc + "password:\n\n" + s,
		"list after an unclear line":       esc + "Mup \"passwords\": [\n  \"hunter2a\",\n  \"" + s + "\"\n]",
		"key from its middle, unclear":     join(multilineKey("", "", map[int]string{2: multilineBusy})[1:]),
		"key from its middle, NUL":         join(multilineKey("", "", map[int]string{2: "\x00"})[1:]),
		"key from its middle, unclear end": join(multilineKey("", "", map[int]string{5: multilineBusy + "-----END RSA PRIVATE " + "KEY-----"})[1:]),
		"key begins in a title":            join(multilineKey("", "", map[int]string{0: esc + "]0;t " + begin})),

		// These weren't open.
		"colours":                       esc + "[36mpassword" + esc + "[0m:\n  " + esc + "[33m" + s + esc + "[0m",
		"colour ends on the next line":  esc + "[36mpassword:\n" + s + esc + "[0m x",
		"colour ends before the value":  esc + "[36mpassword\n" + esc + "[0m= " + s,
		"the same without ESC":          "[36mpassword\n[0m= " + s,
		"CRLF":                          esc + "[36mpassword" + esc + "[0m:\r\n" + s + "\r\n",
		"block in YAML":                 esc + "[36mpassword" + esc + "[0m: |\n  " + esc + "[32m" + s,
		"pair":                          esc + "[36mname" + esc + "[0m: DB_PASSWORD\n" + esc + "[36mvalue" + esc + "[0m: " + s,
		"JSON":                          "{\n  " + esc + "[34m\"password\"" + esc + "[0m:\n    \"" + s + "\"\n}",
		"list in JSON":                  "\"passwords\": [\n  \"hunter2a\",\n  \"" + s + "\"\n]",
		"text in quotes":                "password: \"abc123\n" + s + "\"",
		"key":                           join(multilineKey("", "", nil)),
		"key with CRLF":                 join(multilineKey("", "\r", nil)),
		"key with colours":              join(multilineKey(esc+"[32m", esc+"[0m", nil)),
		"key with colours and CRLF":     join(multilineKey(esc+"[32m", esc+"[0m\r", nil)),
		"key with colours without ESC":  join(multilineKey("[32m", "[0m", nil)),
		"key with an unclear line":      join(multilineKey("", "", map[int]string{2: multilineBusy})),
		"key with a NUL":                join(multilineKey("", "", map[int]string{2: "\x00"})),
		"key with an unclear beginning": join(multilineKey("", "", map[int]string{0: multilineBusy + " " + begin})),
		"key with a colour in BEGIN":    join(multilineKey("", "", map[int]string{0: strings.Replace(begin, "PRIVATE", "PRI"+esc+"[0mVATE", 1)})),
	} {
		t.Run(name, func(t *testing.T) {
			got := logsOf(t, message)[0]
			for _, secret := range []string{s, multilineBody[20:50], multilineEnd[:13]} {
				assert.NotContains(t, got, secret)
			}
		})
	}
}

// Ordinary messages keep all of their lines, and only real control characters count for
// the limit.
func TestLogs_MultilineOrdinary(t *testing.T) {
	trace := "ERROR took [31ms] é\n\tat a.B.c(B.java:31)\n\tat [main]\n\n  waited [0m, 5m] <1 %20"
	for name, test := range map[string]struct{ message, want string }{
		"trace":   {trace, trace},
		"colours": {"\x1b[31mERROR\x1b[0m one\n\x1b[36maddr\x1b[0m=1\n\x1b[2mthree\x1b[22m", "ERROR one\naddr=1\nthree"},
		"CRLF":    {"one\r\ntwo", "one \ntwo"},
	} {
		t.Run(name, func(t *testing.T) { assert.Equal(t, test.want, logsOf(t, test.message)[0]) })
	}
	for _, unit := range []string{"plain ", "é ", "x[5] ", "[31ms] ", "<1 ", "a%20b ", `\n `, "line\n"} {
		t.Run("more than 64 KiB of "+unit, func(t *testing.T) {
			assert.True(t, strings.HasPrefix(logsOf(t, strings.Repeat(unit, 70<<10/len(unit)))[0], unit+unit))
		})
	}
}

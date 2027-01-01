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

package podlogs

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/sartorproj/sartor/internal/redact"
)

// ordinary are lines without secrets and colours, some with what looks like one.
const ordinary = `2027-01-01 10:00:00.123  INFO 1 --- [           main] c.e.demo.DemoApplication                 : Started DemoApplication in 3.214 seconds (process running for 3.9)
12:00:00.001 [main] INFO  org.apache.kafka.clients.Metadata - [Producer clientId=p-1] Cluster ID: abc
12:00:00.001 [http-nio-8080-exec-1] WARN  o.h.engine.jdbc.spi.SqlExceptionHelper - SQL Error: 0, SQLState: null
12:00:00.001 [mysql-cj-abandoned-connection-cleanup] DEBUG x - [m] [Main] [MAIN] [metrics] [m-1] [monitor-2]
	at com.example.Foo.bar(Foo.java:31) ~[app.jar!/:1.0.0]
	at java.base/java.util.ArrayList.forEach(ArrayList.java:1511)
Caused by: java.lang.IllegalStateException: array [I@1b6d3586 and [Ljava.lang.String;@4554617c
	... 31 common frames omitted
[GC (Allocation Failure) [PSYoungGen: 33280K->5118K(38400K)] 33280K->5834K(125952K), 0.0051 secs]
[0.031s][info][gc] Using G1
[12.345s][info][gc,start] GC(0) Pause Young (Normal) (G1 Evacuation Pause)
[gc] GC(31) Pause Young 24M->4M(256M) 3.456ms
I0101 10:00:00.123456       1 controller.go:31] "Starting workers" controller="pod" count=5
E0101 10:00:00.123456       1 reflector.go:147] k8s.io/client-go: Failed to watch *v1.Pod: context deadline exceeded
INFO[0031] started server                                addr=":8080"
INFO[0000] x
panic: runtime error: index out of range [31] with length 31
goroutine 31 [running]:
goroutine 1 [select, 31 minutes]:
goroutine 7 [chan receive, 3m]:
main.main()
	/src/main.go:31 +0x1b
main.f({0xc000012345, 0x1b}, 0x31)
level=info ts=2027-01-01T10:00:00Z caller=main.go:31 msg="request done" dur=31ms took=1m31s
{"level":"info","ts":1767261600.12,"caller":"x/y.go:31","msg":"took [31ms]","dur":"0ms"}
{"time":"2027-01-01T10:00:00Z","level":"INFO","msg":"a\tb \"quoted\" \\ path C:\\env\\x","items":[1,31,0],"m":["m","0m"]}
{"msg":"line one\nline two\r\n\tindented","html":"<b>bold</b> &amp; &#39;x&#39; \u003cb\u003e \u0026","unicode":"\u00e9\u4e2d"}
{"query":"sum(rate(http_requests_total{job=\"api\"}[5m])) by (code)","step":"30s"}
10.0.0.1 - - [01/Jan/2027:10:00:00 +0000] "GET /a%20b?x=%7B1%7D&y=1%2B1 HTTP/1.1" 200 612 "-" "Mozilla/5.0 (X11; Linux x86_64)"
10.0.0.1 - - [01/Jan/2027:10:00:00 +0000] "GET /caf%C3%A9 HTTP/2.0" 304 0 "https://a.example/" "curl/8.0"
2027/01/01 10:00:00 [error] 31#31: *1 connect() failed (111: Connection refused) while connecting to upstream, client: 10.0.0.1
2027/01/01 10:00:00 [notice] 1#1: start worker process 33
rate(http_requests_total[5m]) > 3 and increase(x[1m]) and y[30m] and z[1h31m] and q[0m] offset 31m
histogram_quantile(0.9, sum by (le) (rate(d_bucket{le=~"0.[1-9]"}[31m:1m])))
max_over_time(x[31m]) or max_over_time(x[91m:5m]) or x[90m] or x[36m0s] or x[97m30s]
[0ms] [1ms] [5ms] [30ms] [31ms] [32ms] [37ms] [38ms] [90ms] [91ms] [97ms] [99ms] [131ms] [0.31ms]
[0m3s] [1m30s] [31m5s] [3m31s] [0m0.5s] [31m5.2s] [0m 3s] [31m 5s]
took [31ms total] [0ms elapsed] [31m elapsed] [0ms, 31ms] [31ms/req] [31ms-37ms] [0m..5m] [0m, 5m] [31m, 37m] [31m-37m]
[31mb] [32MB] [31m³] [0m/s] [32m/s] [37mm] [35mm film] [0mV] [31mA] [33meters] [31million] [36months]
[31ms][cache] [0ms][db] latency[31ms]=ok
arr[m] = b[m][n]; m[0] = m[1;2]; regex ^[a-z]+[0-9]m$ ^[0-9]+$ ^[^m]*$ [[:alpha:]] [0-9m] ^[main] ^[A-Z]
color: #033 #033033 #0331 issue #31 C# F#
C:\033 \3 \033 path \e \x \env \Users\u1 D:\x1
<esc> <1b> <13> <31>1 2027-01-01T10:00:00Z host app
f(B) (B) (Bytes) f(B)[m] x(B[main]) class A(B[int])
→ ← a ←[main] b → [main] ✓ done ␛ ␊ é 日本語
+----+--------+-------+
| ID | NAME   | SIZE  |
|  1 | web[0] | 31m   |
│ pod │ cpu │ 31m │ 0m │
├─────┼─────┤ ████░░░ 31%
NAME    READY   STATUS    RESTARTS      AGE
web-1   1/1     Running   1 (31m ago)   31m
web-1   31m          128Mi
  31%|███▏      | 31/100 [00:31<01:09,  1.00s/it]
progress [=====>    ] 31% [31/100] [00:31]
2027-01-01 10:00:00 UTC [31] LOG:  database system is ready to accept connections
2027-01-01 10:00:00 UTC [31] LOG:  duration: 31.123 ms  statement: SELECT a[1], b[31] FROM m WHERE x LIKE '%31%' OR y LIKE '%0a%'
1:M 01 Jan 2027 10:00:00.000 * Ready to accept connections tcp
[2027-01-01 10:00:00,123] INFO [KafkaServer id=0] started (kafka.server.KafkaServer)
[2027-01-01 10:00:00 +0000] [1] [INFO] Booting worker with pid: 31
Traceback (most recent call last):
  File "/app/main.py", line 31, in <module>
ERROR:root:list[int] has no attribute 'm'
2027-01-01 10:00:00 UTC | CORE | INFO | (pkg/logs/x.go:31 in Run) | Starting agent
2027-01-01 10:00:00 UTC | TRACE | INFO | (run.go:31 in x) | [lang:go] -> traces received: 31, bytes: 0
[dd.service=web dd.env=prod dd.version=1 dd.trace_id=1234567890123456789 dd.span_id=31] - ok
<script src="a.js"></script> <div class="m">x</div> a < b && c > d
time="2027-01-01T10:00:00Z" level=warning msg="sizes [1;2m] [0;1] [1;31] [38;5;1]"
matrix [[1;2];[3;4]] [[0m] [0]] vec[0m] range[0m]`

func TestLine_Ordinary(t *testing.T) {
	for line := range strings.SplitSeq(ordinary, "\n") {
		got, removed, _ := redact.Line(line)
		assert.Equal(t, line, got)
		assert.Zero(t, removed, "%s", line)
	}
}

// Only the colours are removed, whatever is left of their ESC.
func TestLine_OrdinaryWithColours(t *testing.T) {
	c := func(colour, s string) string { return "\x1b[" + colour + "m" + s + "\x1b[0m" }
	add := func(want, line string) {
		for _, esc := range []string{"\x1b", "", "^[", `\u001b`, "\uFFFD", "#033"} {
			in := strings.ReplaceAll(line, "\x1b", esc)
			got, _, _ := redact.Line(in)
			assert.Equal(t, want, got, "%q", in)
		}
	}
	add("INFO started addr=:8080", c("36", "INFO")+" started "+c("36", "addr")+"=:8080")
	add("[INFO] ready", "["+c("32", "INFO")+"] ready")
	add("[ERROR] [main] x", "["+c("1;31", "ERROR")+"] [main] x")
	add("[31ms] GET /", "["+c("32", "31ms")+"] GET /")
	add("GET / 200 31ms", "GET / "+c("32", "200")+" "+c("90", "31ms"))
	add("[main] ok", c("32", "[main]")+" ok")
	add("took 5s", "took "+c("33", "5s"))
	add("3s ok", c("33", "3s")+" ok")
	add("seconds: 5", c("36", "seconds")+": 5")
	add("s ok", c("36", "s")+" ok")
	e := "\x1b"
	add("note bold", e+"[1mnote"+e+"[22m bold")
	add("2027 INFO http: up port=80", e+"[2m2027"+e+"[0m "+e+"[32mINFO"+e+"[0m "+e+"[1mhttp"+e+"[0m"+e+"[2m:"+e+"[0m up "+e+"[3mport"+e+"[0m"+e+"[2m="+e+"[0m80")
	add("info: on 3000", e+"[32minfo"+e+"[39m: on "+e+"[33m3000"+e+"[39m")
	add("took [31ms] x", c("32", "took")+" [31ms] x")
	add("password=REDACTED", e+"[36mpassword"+e+"[39m=Zq7unlikely9Kw3")
	add("password: REDACTED", e+"[1mpassword"+e+"[22m: "+e+"[2mZq7unlikely9Kw3"+e+"[22m")
	add("[password=REDACTED]", "["+e+"[36mpassword"+e+"[0m=Zq7unlikely9Kw3]")
	add("sent REDACTED now", "sent "+e+"[1m"+inventedTokens[1]+e+"[22m now")
	add("sent [REDACTED] now", "sent ["+e+"[90m"+inventedTokens[1]+e+"[39m] now")
	add("a[m] m=1", "a[m] "+c("35", "m")+"=1")
}

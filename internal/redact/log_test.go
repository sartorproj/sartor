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

package redact

import (
	"encoding/base64"
	mrand "math/rand"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestLog(t *testing.T) {
	// In parts, so that no scanner takes them for real ones.
	const chars = "0123456789abcdefghijABCDEFGHIJ012345678"
	const secret = "hunter-2"
	const strange = "Zq7unlikely9"
	keyLine := strings.Repeat("aB3x", 16)
	for line, want := range map[string]string{
		// named values
		"password=" + secret:                     "password=REDACTED",
		"DB_PASSWORD=" + secret + " user=x":      "DB_PASSWORD=REDACTED user=x",
		"password: hunter":                       "password: REDACTED",
		"password='two words' host=db":           "password='REDACTED' host=db",
		`{"password":"a\"b","user":"x"}`:         `{"password":"REDACTED","user":"x"}`,
		`{"password":"a\\","user":"x"}`:          `{"password":"REDACTED","user":"x"}`,
		`{"msg":"{\"apiKey\":\"k1\",\"a\":1}"}`:  `{"msg":"{\"apiKey\":\"REDACTED\",\"a\":1}"}`,
		`{"msg":"password=abc","a":1}`:           `{"msg":"password=REDACTED","a":1}`,
		`{\"msg\":\"password=abc\"}`:             `{\"msg\":\"password=REDACTED\"}`,
		`{'secret': 'x y', 'a': 1}`:              `{'secret': 'REDACTED', 'a': 1}`,
		`"password":"never closed`:               `"password":"REDACTED`,
		"{Password:abc User:x}":                  "{Password:REDACTED User:x}",
		"token=a&secret=b&page=2":                "token=REDACTED&secret=REDACTED&page=2",
		"Server=db;Password=a;b;User=x":          "Server=db;Password=REDACTED;User=x",
		"AccountKey=" + chars + "==;Suffix=x":    "AccountKey=REDACTED;Suffix=x",
		`{"credentials":{"password":"x"}}`:       `{"credentials":{"password":"REDACTED"}}`,
		`{"token":["a","b"],"c":1}`:              `{"token":[REDACTED],"c":1}`,
		"run --password " + secret + " --user x": "run --password REDACTED --user x",
		"run --api-key=" + secret:                "run --api-key=REDACTED",
		"token => abc1":                          "token => REDACTED",

		`{"password": 12345678,"user":"x"}`:     `{"password": REDACTED,"user":"x"}`,
		"password: " + secret + " at the start": "password: REDACTED at the start",
		"token: abcdefghijUnlikely":             "token: REDACTED",
		"secret: unlikely":                      "secret: REDACTED",
		"user=a password: unlikely host=b":      "user=a password: REDACTED host=b",
		"password=two " + strange + " host=b":   "password=REDACTED host=b",
		"passphrase: correct horse battery":     "passphrase: REDACTED",
		"password is " + strange:                "password is REDACTED",
		"password->" + secret:                   "password->REDACTED",
		`password=ab"` + secret + " x":          "password=REDACTED x",
		"password=ab'" + secret:                 "password=REDACTED",
		`msg="password=ab'` + secret + `" x=1`:  `msg="password=REDACTED" x=1`,
		"Uid=sa;Pwd={a;" + secret + "};Db=x":    "Uid=sa;Pwd={REDACTED};Db=x",
		"password={" + secret:                   "password=REDACTED",
		"password: !!str " + secret:             "password: !!str REDACTED",
		"password: | " + secret:                 "password: | REDACTED",

		// other names
		"DB_PASS=" + secret:               "DB_PASS=REDACTED",
		"db.pass: " + secret:              "db.pass: REDACTED",
		"SARTOR_ENCRYPTION_KEY=" + secret: "SARTOR_ENCRYPTION_KEY=REDACTED",
		"signing-key: " + secret:          "signing-key: REDACTED",
		"SECRET_KEY_BASE=" + secret:       "SECRET_KEY_BASE=REDACTED",
		"routing_key: " + secret:          "routing_key: REDACTED",
		"password_hash=" + secret:         "password_hash=REDACTED",
		"tokenValue=" + secret:            "tokenValue=REDACTED",
		"password[0]=" + secret:           "password[0]=REDACTED",
		"JSESSIONID=" + secret:            "JSESSIONID=REDACTED",
		"session_id=" + secret:            "session_id=REDACTED",
		"signature=" + secret:             "signature=REDACTED",
		"otp=123456":                      "otp=REDACTED",

		// names and values apart
		`{"name":"DB_PASSWORD","value":"` + secret + `"}`: `{"name":"DB_PASSWORD","value":"REDACTED"}`,
		"{Name:DB_PASSWORD Value:" + secret + " From:x}":  "{Name:DB_PASSWORD Value:REDACTED From:x}",
		`<add key="password" value="` + secret + `"/>`:    `<add key="password" value="REDACTED"/>`,
		`{"password":{"value":"` + secret + `"},"a":1}`:   `{"password":{"value":"REDACTED"},"a":1}`,
		`["--password","` + secret + `","-v"]`:            `["--password","REDACTED","-v"]`,
		"args: [--password, " + secret + "]":              "args: [--password, REDACTED]",
		"<password>" + secret + "</password><a>":          "<password>REDACTED</password><a>",

		// escaped
		"password%3D" + secret + "%26a%3D1":               "password%3DREDACTED%26a%3D1",
		"%22password%22%3A%22" + secret + "%22":           "%22password%22%3A%22REDACTED%22",
		`\u0022password\u0022:\u0022` + secret + `\u0022`: `\u0022password\u0022:\u0022REDACTED\u0022`,
		"&quot;password&quot;:&quot;" + secret + "&quot;": "&quot;password&quot;:&quot;REDACTED&quot;",
		`https:\/\/user:` + secret + `@example.com\/a`:    `https:\/\/user:REDACTED\/a`,
		"to jane.doe%40example.com":                       "to REDACTED",

		`{\x22password\x22:\x22` + secret + `\x22}`:               `{\x22password\x22:\x22REDACTED\x22}`,
		`"https:\/\/hooks.` + `slack.com\/services\/T0\/B0\/abc"`: `"REDACTED"`,
		`url=https%3A%2F%2Fhooks.` + `slack.com%2Fservices%2FT0`:  "url=REDACTED",

		// other languages
		"ALTER ROLE app WITH LOGIN PASSWORD '" + secret + "'":             "ALTER ROLE app WITH LOGIN PASSWORD 'REDACTED'",
		`<x:Password Type="text">` + secret + `</x:Password>`:             `<x:Password Type="text">REDACTED</x:Password>`,
		`<property name="password">` + secret + `</property>`:             `<property name="password">REDACTED</property>`,
		`<property name="password" type="text">` + secret + `</property>`: `<property name="password" type="text">REDACTED</property>`,
		"<password >" + secret + "</password>":                            "<password >REDACTED</password>",
		`<password a = "1">` + secret + `</password>`:                     `<password a = "1">REDACTED</password>`,
		`<property name="password" >` + secret + `</property>`:            `<property name="password" >REDACTED</property>`,
		`{"x":"<password a=\"1\">` + secret + `</password>"}`:             `{"x":"<password a=\"1\">REDACTED</password>"}`,
		`{'password': b'` + secret + `', 'a': 1}`:                         `{'password': b'REDACTED', 'a': 1}`,
		`{'password': u'` + secret + `'}`:                                 `{'password': u'REDACTED'}`,
		`password=r"` + secret + `"`:                                      `password=r"REDACTED"`,
		"DB_PASS=987654":                                                  "DB_PASS=REDACTED",
		"MYSQL_PASS: 987654":                                              "MYSQL_PASS: REDACTED",
		"credentials=1234567":                                             "credentials=REDACTED",
		"mysqldump --password " + secret + " shop > /backup/x.sql":        "mysqldump --password REDACTED shop > /backup/x.sql",
		"tool --token " + secret + " 2>&1":                                "tool --token REDACTED 2>&1",
		"password is " + strange + " -> retry":                            "password is REDACTED -> retry",
		"CREATE USER a PASSWORD '" + secret + "'; SELECT a->'b'":          "CREATE USER a PASSWORD 'REDACTED'; SELECT a->'b'",

		// addresses without a scheme
		"GET /cb?code=" + strange + "&state=1 200": "GET /cb?code=REDACTED&state=1 200",
		"GET /f?a=1&sig=" + strange + "%3D 200":    "GET /f?a=1&sig=REDACTED 200",
		`"GET /cb?a=1\u0026code=` + strange + `"`:  `"GET /cb?a=1\u0026code=REDACTED"`,

		// headers
		`Cookie: theme="dark"; session=` + secret:         "Cookie: REDACTED",
		`{"h":"Cookie: a=\"b\"; c=` + secret + `","x":1}`: `{"h":"Cookie: REDACTED","x":1}`,
		"authorization: apikey " + secret:                 "authorization: REDACTED",
		"authorization: hmac " + secret:                   "authorization: REDACTED",
		"X-Auth: " + secret:                               "X-Auth: REDACTED",
		"sent Basic dTpacTd4":                             "sent Basic REDACTED",
		"Authorization: Bearer abc":                       "Authorization: REDACTED",
		"authorization: basic abc":                        "authorization: REDACTED",
		`curl -H "Authorization: token abc" http://a/b`:   `curl -H "Authorization: REDACTED" http://a/b`,
		`{"Authorization":["Bearer abc"],"a":1}`:          `{"Authorization":[REDACTED],"a":1}`,
		"map[Authorization:[Bearer abc] Host:[a]]":        "map[Authorization:[REDACTED] Host:[a]]",
		"Set-Cookie: sid=abc; Path=/":                     "Set-Cookie: REDACTED",
		"sent Bearer " + chars:                            "sent Bearer REDACTED",

		// addresses
		"postgres://u:p'" + secret + "@h/d failed":                                  "postgres://REDACTED failed",
		"postgres://u:p " + secret + "@h/d failed":                                  "postgres://REDACTED failed",
		"postgres://u:p<" + secret + "@h/d":                                         "postgres://REDACTED",
		"u:" + secret + "@db.internal:5432/x":                                       "REDACTED@db.internal:5432/x",
		"oracle/" + secret + "@//db:1521/X":                                         "REDACTED@//db:1521/X",
		"jdbc:oracle:thin:scott/" + secret + "@h:1521:x":                            "jdbc:oracle:thin:REDACTED@h:1521:x",
		"https://api." + "telegram.org/bot123456789:" + chars + "/send":             "https://api." + "telegram.org/botREDACTED/send",
		"GET https://user:pw@example.com/a?page=2 200":                              "GET https://example.com/a?page=REDACTED 200",
		"redis://:pw@cache:6379/0, retrying":                                        "redis://cache:6379/0, retrying",
		"app:p@ss:w/d@tcp(db:3306)/shop":                                            "REDACTED@tcp(db:3306)/shop",
		`dsn="app:pw@unix(/run/db.sock)/shop"`:                                      `dsn="REDACTED@unix(/run/db.sock)/shop"`,
		`parse "http://u:12/pw@h": invalid port ":12" after host`:                   `parse "REDACTED": invalid port "REDACTED" after host`,
		`{"e":"parse \"http://u:12/pw@h\": invalid port \":12\" after host","a":1}`: `{"e":"parse \"REDACTED\": invalid port \"REDACTED\" after host","a":1}`,
		"POST https://hooks." + "slack.com/services/T0/B0/abc failed":               "POST REDACTED failed",

		// keys and tokens
		"-----BEGIN RSA " + "PRIVATE KEY-----":                                                    "REDACTED",
		`{"key":"-----BEGIN ` + `PRIVATE KEY-----\nabc\n-----END ` + `PRIVATE KEY-----\n","a":1}`: `{"key":"REDACTED\n","a":1}`,
		keyLine:                                  "REDACTED",
		"12:00:00 " + keyLine + "\n":             "12:00:00 REDACTED\n",
		"id AK" + "IA" + "ABCDEFGHIJ234567 used": "id REDACTED used",
		"AI" + "za" + chars[:35]:                 "REDACTED",
		"xo" + "xb-" + chars:                     "REDACTED",
		"sk_" + "live_" + chars:                  "REDACTED",
		"s" + "k-" + chars:                       "REDACTED",
		"np" + "m_" + chars[:36]:                 "REDACTED",
		"S" + "G." + chars[:22] + "." + chars:    "REDACTED",
		"gh" + "p_" + chars:                      "REDACTED",
		"ey" + "Jhbg.eyJpc3M.c2ln x":             "REDACTED x",

		"hv" + "s." + chars:                              "REDACTED",
		"dckr" + "_pat_" + chars:                         "REDACTED",
		"h" + "f_" + chars:                               "REDACTED",
		"AGE-SECRET-" + "KEY-1" + strings.ToUpper(chars): "REDACTED",
		"tls.key: " + base64.StdEncoding.EncodeToString([]byte("-----BEGIN "+"PRIVATE KEY-----\n"+keyLine)): "tls.key: REDACTED",
		`{"msg":"` + keyLine[:60] + `Ab1x","a":1}`:                                                          `{"msg":"` + `REDACTED","a":1}`,

		// people
		"to jörg.müller@example.com":                 "to REDACTED",
		"to info@münchen.de":                         "to REDACTED",
		"mail to jane.doe+x@mail.example.com failed": "mail to REDACTED failed",
		"IBAN DE89 3704 0044 0532 0130 00 used":      "IBAN REDACTED used",
		"from GB82WEST12345698765432XY":              "from REDACTEDXY",
		"card 4111 1111 1111 1111 12/30":             "card REDACTED 12/30",
		"card=4111-1111-1111-1111":                   "card=REDACTED",
		"2026 5555555555554444":                      "2026 REDACTED",
		"id 1234 3782 822463 10005 7":                "id 1234 REDACTED 7",
	} {
		got, removed := Log(line)
		assert.Equal(t, want, got)
		assert.Equal(t, max(1, strings.Count(want, placeholder)), removed, line)
		again, removed := Log(got)
		assert.Equal(t, got, again, "a clean line stays as it is")
		assert.Zero(t, removed, got)
	}
}

// Of an address with escapes nothing is left if any value in it may be secret.
func TestLog_EscapedQuery(t *testing.T) {
	for _, line := range []string{
		`"https:\/\/files.example.com\/f?sv=1&sig=hunter-2"`, `"https:\/\/files.example.com\/f?sv=1&token=hunter-2"`,
		`"https:\/\/files.example.com\/f?sv=hunter-2"`,
	} {
		got, removed := Log(line)
		assert.Equal(t, `"REDACTED"`, got)
		assert.Positive(t, removed)
	}
}

func TestLog_NothingToRemove(t *testing.T) {
	for _, line := range []string{
		"", " ", "GET /healthz 200 1.2ms", "ÄÖ 日本 \xff\xfe",
		"invalid token: expired", "the token: must be set", "password: must not be empty", "the flag --token is missing",
		"authorization: denied for this user", "authorization: failed", "tokens: 512", "max_tokens=512", "tokenizer=fast",
		`{"token":null,"password":"","secret":false}`, "password=***", "secret: <nil>",
		"https://example.com/a/b, https://example.com/c.", "git@github.com:example/repo.git",
		"image registry.example.com/app@sha256:" + strings.Repeat("0a", 32),
		"trace 4bf92f3577b34da6a3ce929d0e0e4736", "commit " + strings.Repeat("0a", 20),
		"at 1767182400123456789, 1767182400123456 and 2026-12-31 13:49:00.123456789",
		"4111111111111112", "DE00370400440532013000", "XX89370400440532013000", "ratio 0.4111111111111111", "41111111111111111",
		`invalid character '<' looking for beginning of value`, `parsing "abc": invalid syntax`,
		// what people look for
		"dial tcp 10.0.0.1:5432: connect: connection refused", "Error: connect ECONNREFUSED 127.0.0.1:6379",
		"Memory cgroup out of memory: Killed process 1234 (java) total-vm:8123456kB, anon-rss:4123456kB, file-rss:0kB",
		`Caused by: org.postgresql.util.PSQLException: FATAL: password authentication failed for user "app"`,
		"ERROR 1045 (28000): Access denied for user 'app'@'10.0.0.3' (using password: YES)",
		"\tat com.example.TokenService.token(TokenService.java:42)", "java.lang.IllegalStateException: cookie: null",
		"failed to get token: context deadline exceeded", "failed to get token: oauth2: cannot fetch token: 401 Unauthorized",
		`failed to refresh token: Post "https://idp.example.com/token": dial tcp: lookup idp.example.com: no such host`,
		"failed to load credentials: NoCredentialProviders: no valid providers in chain", "SyntaxError: Unexpected token: }",
		"secret: open /etc/secret/x: no such file or directory", `secret "db-creds" not found`, "references non-existent secret key: password",
		`secrets is forbidden: User "system:serviceaccount:shop:web" cannot list resource "secrets" in API group ""`,
		"authorization: RBAC: access denied for the user", "Authorization: Failed to reach http://opa:8181/v1/data",
		`{"credentials":{"user":"x"},"secret":{"name":"db"}}`, "tokens=512 max_token=4096", "GET /errors?code=404 200", "exit code=137 sig=9",
		`<token type="x"/>`, `<a href="x">basic</a>`, "bypass=true", "first pass: done", "http://web:8080\" said bob@x",
		"a file in /var/lib/Data1/aaaaaaaaaa/bbbbbbbbbb/cccccccccc/dddddddddd/eeeeeeeeee/f is gone",
	} {
		got, removed := Log(line)
		assert.Equal(t, line, got)
		assert.Zero(t, removed, line)
	}
}

func TestLog_Probes(t *testing.T) {
	const s = "Zq7unlikely9"
	for _, line := range []string{
		"DB_PASS=" + s, "db.pass=" + s, "pass: " + s, "ENCRYPTION_KEY=" + s, "SARTOR_ENCRYPTION_KEY=" + s, "SIGNING_KEY=" + s,
		"SECRET_KEY_BASE=" + s, "routing_key: " + s, "signature=" + s, "session_id=" + s, "JSESSIONID=" + s, "password_hash=" + s,
		"password[0]=" + s, "otp=" + s, "client-secret-value: " + s, "tokenValue=" + s,
		`{"name":"DB_PASSWORD","value":"` + s + `"}`, `{Name:DB_PASSWORD Value:` + s + `}`, "- name: DB_PASSWORD value: " + s,
		`"password", "` + s + `"`, `password = "` + s + `"`, "password is " + s, "password->" + s,
		"Driver=ODBC;Uid=sa;Pwd={" + s + "};Database=x", "password={" + s, "PWD={a;" + s + "}",
		"password=two " + s, "passphrase: correct horse " + s, `password=ab"` + s, `password=ab'` + s, "password=a," + s,
		`Cookie: theme="dark"; session=` + s, "Authorization: ApiKey " + s, "authorization: apikey " + s, "authorization: hmac " + s, "X-Auth: " + s,
		"password%3D" + s, "%22password%22%3A%22" + s + "%22", `\u0022password\u0022:\u0022` + s + `\u0022`, "&quot;password&quot;:&quot;" + s + "&quot;", "<password>" + s + "</password>", `<add key="password" value="` + s + `"/>`,
		"password=\x1b[31m" + s + "\x1b[0m", "password\uff1a" + s,
		"postgres://u:p'" + s + "@h/d", "postgres://u:p w" + s + "@h/d", "postgres://u:p<" + s + "@h/d", "u:" + s + "@tcp(h)/d", "u:" + s + "@db.internal:5432/x", "oracle/" + s + "@//db:1521/X",
		"https://api.telegram.example.com/bot123456789:AAE" + s + s + "/sendMessage", "jdbc:oracle:thin:scott/" + s + "@h:1521:x",
		"hvs.CAESI" + s + s, "dckr_pat_" + s + s, "hf_" + s + s, "AGE-SECRET-KEY-1" + strings.ToUpper(s+s),
		"args: [--password, " + s + "]", `["--password","` + s + `"]`, "password=REDACTED" + s,
		`{"password":{"value":"` + s + `"}}`, "token:\t" + s, `password: !!str ` + s, "password: |" + s, "password: | " + s,
		"mysqldump --password " + s + " shop > /backup/x.sql", "tool --token " + s + " 2>&1", "tool --api-key " + s + " a->b",
		"password is " + s + " -> retry", "password was " + s + " > x", "ALTER ROLE a PASSWORD '" + s + "' > x",
		"CREATE USER a PASSWORD '" + s + "'; SELECT a->'b'", "--password '" + s + "' > x", "--password key=" + s + " > x",
		"GET /cb?code=" + s + "&state=1", "GET /cb?state=1&SIG=" + s, "/cb%3Fcode%3D" + s, `\/cb?code=` + s,
		"token: 'a1b2c3' Authorization: Bearer " + s + s + " api_key: '" + s + "'", `token: "a1b2c3" Cookie: a=b api_key: "` + s + `"`,
		"password=REDACTED-" + s, "password: REDACTED/" + s, "password=REDACTED " + s, "REDACTEDghp_" + s + s, "AKIA" + strings.Repeat("A1", 8) + "sk-" + s + s,
		`{"msg":"keys:\nghp_` + s + s + `"}`, `{"msg":"sent:\tBearer ` + s + s + `"}`,
		"https://u:p@x.example.com/a%20b?token=" + s, "https://x.example.com/a?token=" + s + "&q=a%20b",
	} {
		got, removed := Log(line)
		assert.NotContains(t, got, s, line)
		assert.NotContains(t, got, strings.ToUpper(s), line)
		assert.Positive(t, removed, line)
	}
}

// slower is how many times longer tests can take, which is more with -race.
var slower time.Duration = 1

// Tokens with a fixed length and nothing between them are removed together. One by one, a
// line of 32 KiB takes seconds.
func TestLog_RowsOfTokens(t *testing.T) {
	const chars = "Zq8Lw3Xn5Vb7Kt2Mr9Pd4Hs6Jf1Gc0YaUeIo"
	upper := strings.ToUpper(chars)
	tokens := []string{"AKIA" + upper[:16], "AIza" + chars[:35], "npm_" + chars, "AGE-SECRET-KEY-1" + (upper + upper)[:58], "xoxb-" + chars[:10]}
	for _, first := range tokens {
		for _, second := range tokens {
			part := first + second
			line := strings.Repeat(part, (32<<10)/len(part))
			began := time.Now()
			clean, removed := Log(line)
			assert.Less(t, time.Since(began), slower*2*time.Second, part)
			assert.Positive(t, removed, part)
			assert.NotContains(t, clean, chars[2:12], part)
			assert.NotContains(t, clean, upper[2:12], part)
		}
	}
}

// Names that look like tags with attributes don't each look at the rest of the line.
func TestLog_RowsOfAttributes(t *testing.T) {
	for _, part := range []string{`password a="`, "token x = '", `secret a=\"`} {
		for _, end := range []string{"", ">"} {
			line := strings.Repeat(part, (32<<10)/len(part)) + end
			began := time.Now()
			Log(line)
			assert.Less(t, time.Since(began), slower*700*time.Millisecond, "%s%s", part, end)
		}
	}
	got, _ := Log(`<password a="` + strings.Repeat("x", 900) + `">hunter-2</password>`)
	assert.NotContains(t, got, "hunter")
}

// Line ends stay, also with colours.
func TestLine_SeveralLines(t *testing.T) {
	got, removed, _ := Line("\x1b[31mpanic\x1b[0m: x\n\n\tat main\n\x1b[1mpassword\x1b[0m=hunter-2\nend")
	assert.Equal(t, "panic: x\n\n\tat main\npassword=REDACTED\nend", got)
	assert.Equal(t, 1, removed)
}

func TestReadings(t *testing.T) {
	for s, want := range map[string]int{
		"ready": 1, "café 🎉 [5] a<1 [31ms]": 1, "❤️ ok": 1, "\ufeff{}": 1, "\x1b[32mINFO\x1b[0m ok": 1,
		"a\u200bb": 2, "a\u200bb\u00adc\ufeffd\u202ee": 16, "a\u200bb\u200bc\u200bd\u200be\u200bf": 0,
	} {
		assert.Equal(t, want, Readings(s), "%q", s)
	}
}

func TestLine_StringSequences(t *testing.T) {
	const secret = "Zq7unlikely9Kw3"
	for _, line := range []string{
		"\x1bPq password:\n\x1b[32m" + secret,
		"\x1bX password:\x07\n" + secret,
		"\x1b^ password:\x07\n" + secret,
		"\x1b_ password:\x07\n" + secret,
		"\x1b]0;password:\x07 " + secret,
		"\x1bPq password:\x1b\\ " + secret,
		// The first ESC of two doesn't hide the second one.
		"\x1b\x1b]0;password:\x07 " + secret,
		"\x1b\x1b]0;password:\n\x1b[32m" + secret,
		"\x1b\x1bPq password:\n\x1b[32m" + secret,
		// As many secrets as without the sequences, but other ones.
		"token\x1b]0;x\x07=Other5Value8x\n\x1b]0;password:\x07 " + secret,
		"token=\x1b]0;is a\x07Other5Value8x\n\x1b]0;password:\x07 " + secret,
		"\x1b]8;;http://docs/x\x1b\\token\x1b]8;;\x1b\\=Other5Value8x\n\x1b]0;password:\x07 " + secret,
		"\x1b]0;pass\u200bword:\x07 " + secret,
	} {
		got, _, _ := Line(line)
		assert.Equal(t, LeftOutUnclear, got, "%q", line)
	}
	got, _, _ := Line("a\x1b]0;title\x07b")
	assert.Equal(t, "ab", got)
	got, _, _ = Line("warning: x [\x1b]8;;https://docs.example.com/Warning-Options.html#index-Wunused\x1b\\-Wunused\x1b]8;;\x1b\\]")
	assert.Equal(t, "warning: x [-Wunused]", got)
}

func TestNext(t *testing.T) {
	for line, want := range map[string]Follows{
		"": FollowsNothing, "ready": FollowsNothing, `{"token":"abc","ms":12}`: FollowsNothing, "the flag needs a token": FollowsNothing,
		"bypass:": FollowsNothing, "user:": FollowsNothing, "password=x": FollowsNothing,
		"password:": FollowsValue, `"api_key" => "`: FollowsValue, "DB_PASSWORD_1 = ": FollowsValue, "password[0]:": FollowsValue,
		"tokens: [": FollowsList, "password: |": FollowsBlock, "password: >-2": FollowsBlock,
		"- name: DB_PASSWORD": FollowsPair, `"key": "token",`: FollowsPair,
	} {
		assert.Equal(t, want, Next(line), line)
	}
}

func FuzzLog(f *testing.F) {
	for _, seed := range []string{`password=\"x`, "token:[", "DE89", "4111 1111 ", `secret='\`, "a:b@tcp(", "--password "} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, line string) {
		if clean, removed := Log(line); removed == 0 && clean != line {
			t.Errorf("%q became %q, which isn't counted", line, clean)
		}
		const secret = "Zq7-unlikely"
		if clean, _ := Log(line + "\npassword=" + secret); !strings.Contains(line, "pass") && strings.Contains(clean, secret) {
			t.Errorf("a password after %q stays", line)
		}
	})
}

// A short, fixed run of the fuzz test, so that it is part of every test run.
func TestLog_ShortFuzz(t *testing.T) {
	r := mrand.New(mrand.NewSource(1))
	fragments := []string{`password="x`, "token:[", "DE89", "4111 1111 ", `secret='\`, "a:b@tcp(", "--password ",
		"-----BEGIN PRIVATE KEY-----", "aB3x", "%3D", "&quot;", "eyJhbGc", "x@y.example", "Authorization: Bearer ", "cookie:", "{", "}", "[", `\`, `"`, "'",
		"\x1b[31m", "DE89370400440532013000", "4111111111111111", "p@ss:w@d", "https://u:p@h/x?y=1 "}
	for i := range 3000 {
		var b strings.Builder
		for j, count := 0, 1+r.Intn(6); j < count; j++ {
			b.WriteString(fragments[r.Intn(len(fragments))])
		}
		line := b.String()
		clean, removed := Log(line)
		if removed == 0 && clean != line {
			t.Fatalf("iteration %d: %q became %q, which isn't counted", i, line, clean)
		}
		const secret = "Zq7-unlikely"
		if clean, _ := Log(line + "\npassword=" + secret); !strings.Contains(line, "pass") && strings.Contains(clean, secret) {
			t.Fatalf("iteration %d: a password after %q stays", i, line)
		}
	}
}

func BenchmarkLog(b *testing.B) {
	line := `{"level":"info","msg":"request done","path":"/api/v1/orders?page=2","status":200,"token":"abc","ms":12}`
	b.SetBytes(int64(len(line)))
	for b.Loop() {
		Log(line)
	}
}

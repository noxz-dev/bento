package secret_test

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"testing"

	"bento/internal/secret"
)

const masked = "[redacted]"

func TestRedact(t *testing.T) {
	const special = `p@ss/w+rd &"é<%=`
	const pem = "-----BEGIN KEY-----\nMIIabcdefgh\nshort\n-----END KEY-----"
	long := strings.Repeat("abcdefgh", 3)
	asJSON, err := json.Marshal(special)
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name   string
		values []string
		in     string
		want   string
	}{
		{"raw", []string{"hunter2hunter2"}, "pw=hunter2hunter2;", "pw=" + masked + ";"},
		{"several", []string{"first-secret", "second-secret"}, "first-secret second-secret first-secret", masked + " " + masked + " " + masked},
		{"whole text", []string{"hunter2hunter2"}, "hunter2hunter2", masked},
		{"nothing to find", []string{"hunter2hunter2"}, "hunter2hunter", "hunter2hunter"},
		{"short values stay", []string{"seven77", ""}, "seven77", "seven77"},
		{"overlapping values", []string{"abcdefghij", "fghijklmno"}, "<abcdefghijklmno>", "<" + masked + ">"},
		{"one value inside another", []string{"abcdefgh", long}, "<" + long + ">", "<" + masked + ">"},
		{"value begins again inside itself", []string{"aabaabaac"}, "aabaabaabaac", "aab" + masked},
		{"query escaped", []string{special}, "q=" + url.QueryEscape(special), "q=" + masked},
		{"path escaped", []string{special}, "/x/" + url.PathEscape(special) + "/y", "/x/" + masked + "/y"},
		{"escaped with lower case hex", []string{special}, "q=p%40ss%2fw%2brd%20%26%22%c3%a9%3c%25%3d", "q=" + masked},
		{"in a URL", []string{special}, (&url.URL{Scheme: "amqp", User: url.UserPassword("u", special), Host: "h"}).String(), "amqp://u:" + masked + "@h"},
		{"in JSON", []string{special}, string(asJSON), `"` + masked + `"`},
		{"line of a value with several", []string{pem}, "read MIIabcdefgh ok", "read " + masked + " ok"},
		{"password of a URL value", []string{"mongodb://u:longpassword@h1:1,h2:2/db?x=y"}, "auth failed for longpassword", "auth failed for " + masked},
		{"escaped password of a URL value", []string{"postgres://u:long%2Fpassword@h/db"}, "long/password long%2Fpassword", masked + " " + masked},
	} {
		if got := secret.NewRedactor(tt.values).Redact(tt.in); got != tt.want {
			t.Errorf("%s:\n got %s\nwant %s", tt.name, got, tt.want)
		}
	}
	var none *secret.Redactor
	if none.Redact("text") != "text" {
		t.Error("a nil redactor changes text")
	}
}

// After redaction the Base64 text must not reveal any byte of the value, at any
// position and whatever surrounds it.
func TestRedactBase64(t *testing.T) {
	encodings := map[string]*base64.Encoding{
		"std": base64.StdEncoding, "raw std": base64.RawStdEncoding,
		"url": base64.URLEncoding, "raw url": base64.RawURLEncoding,
	}
	for _, value := range []string{"hunter2!", "hunter2!?", "\xff\xfe\xfd~~~???>>>", strings.Repeat("s3cret/", 9)} {
		r := secret.NewRedactor([]string{value})
		if len([]rune(value)) < 8 {
			t.Fatalf("bad test value %q", value)
		}
		for name, enc := range encodings {
			for before := range 7 {
				for after := range 4 {
					plain := strings.Repeat("u", before) + value + strings.Repeat("v", after)
					text := "Authorization: Basic " + enc.EncodeToString([]byte(plain)) + " end"
					got := r.Redact(text)
					rest, ok := strings.CutPrefix(got, "Authorization: Basic ")
					if !ok || !strings.HasSuffix(got, " end") || strings.Count(got, masked) != 1 {
						t.Fatalf("%s, %d before, %d after: %s", name, before, after, got)
					}
					left, right, _ := strings.Cut(strings.TrimSuffix(rest, " end"), masked)
					if len(left) > before*8/6 || len(strings.TrimRight(right, "=")) > (after*8+5)/6 {
						t.Errorf("%s, %d before, %d after: characters of the value remain in %s", name, before, after, got)
					}
				}
			}
		}
	}
}

func BenchmarkRedact(b *testing.B) {
	line := strings.Repeat(`{"level":"info","msg":"request handled","path":"/api/v1/orders","ms":12} `, 14)
	for _, n := range []int{10, 1000} {
		values := make([]string, n)
		for i := range values {
			values[i] = fmt.Sprintf("postgres://user:%032d@db/app", i)
		}
		r := secret.NewRedactor(values)
		b.Run(fmt.Sprintf("%d values", n), func(b *testing.B) {
			b.SetBytes(int64(len(line)))
			for b.Loop() {
				r.Redact(line)
			}
		})
	}
}

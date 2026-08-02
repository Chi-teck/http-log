package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"
)

var (
	separator = strings.Repeat("—", 60)
	dateRe    = regexp.MustCompile(`(?m)^Date:(\s+)(.+)$`)
)

// errReader fails every read, standing in for a client that dies mid-upload.
type errReader struct{ err error }

func (r errReader) Read([]byte) (int, error) { return 0, r.err }

// setOutput swaps the handler output and returns the previous writer.
func setOutput(w io.Writer) io.Writer {
	outMu.Lock()
	defer outMu.Unlock()
	prev := stdout
	stdout = w
	return prev
}

// capture redirects the handler output into a buffer for the duration of fn.
func capture(t *testing.T, fn func()) string {
	t.Helper()
	var buf bytes.Buffer
	prev := setOutput(&buf)
	defer setOutput(prev)
	fn()
	// Read the buffer under the lock; the deferred unlock runs before the
	// deferred swap, so this cannot deadlock.
	outMu.Lock()
	defer outMu.Unlock()
	return buf.String()
}

// plain disables colored output for the duration of the test.
func plain(t *testing.T) {
	t.Helper()
	prev := useColor
	useColor = false
	t.Cleanup(func() { useColor = prev })
}

// serve runs the handler and returns the recorded response along with the
// output it printed.
func serve(t *testing.T, r *http.Request) (*httptest.ResponseRecorder, string) {
	t.Helper()
	rec := httptest.NewRecorder()
	output := capture(t, func() { handler(rec, r) })
	return rec, output
}

// normalizeDate replaces the timestamp with a fixed placeholder.
func normalizeDate(output string) string {
	return dateRe.ReplaceAllString(output, "Date:${1}<date>")
}

func TestHandlerResponse(t *testing.T) {
	plain(t)

	rec, _ := serve(t, httptest.NewRequest(http.MethodGet, "/", nil))

	if rec.Code != http.StatusOK {
		t.Errorf("status = %d, want %d", rec.Code, http.StatusOK)
	}
	if got, want := rec.Header().Get("Content-Type"), "text/plain; charset=utf-8"; got != want {
		t.Errorf("Content-Type = %q, want %q", got, want)
	}
	if got, want := rec.Body.String(), "OK\n"; got != want {
		t.Errorf("body = %q, want %q", got, want)
	}
}

func TestHandlerOutputWithoutHeadersAndBody(t *testing.T) {
	plain(t)

	_, output := serve(t, httptest.NewRequest(http.MethodGet, "/", nil))

	want := "--- General ---\n" +
		"Date:     <date>\n" +
		"Method:   GET\n" +
		"URL:      http://example.com/\n" +
		"Protocol: HTTP/1.1\n" +
		"Remote:   192.0.2.1:1234\n" +
		"\n" +
		"--- Headers ---\n" +
		separator + "\n"

	if got := normalizeDate(output); got != want {
		t.Errorf("output =\n%q\nwant\n%q", got, want)
	}
}

func TestHandlerOutputWithHeadersAndBody(t *testing.T) {
	plain(t)

	r := httptest.NewRequest(http.MethodPost, "http://example.com/hook?id=42", strings.NewReader(`{"event":"ping"}`))
	r.Header.Set("Zeta", "z")
	r.Header.Set("Alpha", "a")
	r.Header.Add("Accept", "text/html")
	r.Header.Add("Accept", "application/json")

	_, output := serve(t, r)

	want := "--- General ---\n" +
		"Date:     <date>\n" +
		"Method:   POST\n" +
		"URL:      http://example.com/hook?id=42\n" +
		"Protocol: HTTP/1.1\n" +
		"Remote:   192.0.2.1:1234\n" +
		"\n" +
		"--- Headers ---\n" +
		"Accept: text/html, application/json\n" +
		"Alpha:  a\n" +
		"Zeta:   z\n" +
		"\n" +
		"--- Body (16 bytes) ---\n" +
		`{"event":"ping"}` + "\n" +
		separator + "\n"

	if got := normalizeDate(output); got != want {
		t.Errorf("output =\n%q\nwant\n%q", got, want)
	}
}

func TestHandlerHTTPSScheme(t *testing.T) {
	plain(t)

	// httptest.NewRequest populates Request.TLS for an https target.
	_, output := serve(t, httptest.NewRequest(http.MethodGet, "https://example.com/secure", nil))

	if want := "URL:      https://example.com/secure\n"; !strings.Contains(output, want) {
		t.Errorf("output does not contain %q:\n%s", want, output)
	}
}

func TestHandlerDate(t *testing.T) {
	plain(t)

	before := time.Now().Truncate(time.Second)
	_, output := serve(t, httptest.NewRequest(http.MethodGet, "/", nil))
	after := time.Now()

	m := dateRe.FindStringSubmatch(output)
	if m == nil {
		t.Fatalf("no date line in output:\n%s", output)
	}
	got, err := time.ParseInLocation(timeLayout, m[2], time.Local)
	if err != nil {
		t.Fatalf("date %q does not match layout %q: %v", m[2], timeLayout, err)
	}
	if got.Before(before) || got.After(after) {
		t.Errorf("date = %v, want between %v and %v", got, before, after)
	}
}

func TestHandlerEmptyBody(t *testing.T) {
	plain(t)

	_, output := serve(t, httptest.NewRequest(http.MethodPost, "/", strings.NewReader("")))

	if strings.Contains(output, "--- Body") {
		t.Errorf("output has a body section for an empty body:\n%s", output)
	}
}

func TestHandlerBodyAtLimit(t *testing.T) {
	plain(t)

	r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(strings.Repeat("x", bodyLimit)))

	_, output := serve(t, r)

	if want := fmt.Sprintf("--- Body (%d bytes) ---\n", bodyLimit); !strings.Contains(output, want) {
		t.Errorf("output does not contain %q", want)
	}
	if strings.Contains(output, "truncated") {
		t.Error("a body of exactly the limit is reported as truncated")
	}
}

func TestHandlerBodyReadError(t *testing.T) {
	plain(t)

	body := io.MultiReader(strings.NewReader("partial"), errReader{errors.New("boom")})
	_, output := serve(t, httptest.NewRequest(http.MethodPost, "/", body))

	if want := "--- Body (7 bytes, read error: boom) ---\n"; !strings.Contains(output, want) {
		t.Errorf("output does not contain %q:\n%s", want, output)
	}
}

func TestHandlerBodyLimit(t *testing.T) {
	plain(t)

	const limit = bodyLimit
	r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(strings.Repeat("x", limit+512)))

	_, output := serve(t, r)

	marker := fmt.Sprintf("--- Body (%d bytes, truncated) ---\n", limit)
	_, rest, ok := strings.Cut(output, marker)
	if !ok {
		t.Fatalf("output does not contain %q", marker)
	}
	body, _, ok := strings.Cut(rest, "\n"+separator)
	if !ok {
		t.Fatal("body section is not terminated by a separator")
	}
	if len(body) != limit || strings.Trim(body, "x") != "" {
		t.Errorf("logged body = %d bytes, want %d bytes of %q", len(body), limit, "x")
	}
}

func TestHandlerColor(t *testing.T) {
	prev := useColor
	useColor = true
	t.Cleanup(func() { useColor = prev })

	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.Header.Set("Alpha", "a")
	_, output := serve(t, r)

	for _, want := range []string{
		"\x1b[33m--- General ---\x1b[0m",
		"\x1b[36mMethod\x1b[0m:",
		"\x1b[33m--- Headers ---\x1b[0m",
		"\x1b[36mAlpha\x1b[0m:",
	} {
		if !strings.Contains(output, want) {
			t.Errorf("output does not contain %q:\n%q", want, output)
		}
	}
}

func TestHandlerSanitizesControlCharacters(t *testing.T) {
	plain(t)

	r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader("\x1b[2Jcleared\r\n"))
	r.Header.Set("X-Evil", "\x1b]0;pwned\x07")

	_, output := serve(t, r)

	if strings.ContainsAny(output, "\x1b\r") {
		t.Errorf("output still contains raw control characters:\n%q", output)
	}
	for _, want := range []string{
		"X-Evil: ␛]0;pwned␇\n",
		"␛[2Jcleared\n",
	} {
		if !strings.Contains(output, want) {
			t.Errorf("output does not contain %q:\n%q", want, output)
		}
	}
}

func TestSanitize(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{"escape", "\x1b[31mred\x1b[0m", "␛[31mred␛[0m"},
		{"newline and tab kept", "a\tb\nc", "a\tb\nc"},
		{"carriage return dropped", "a\r\nb", "a\nb"},
		{"delete", "a\x7fb", "a␡b"},
		{"c1 control", "a\u009bb", "a\ufffdb"},
		{"invalid utf-8", "a\x9bb", "a\ufffdb"},
		{"printable text", "héllo ✓", "héllo ✓"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := sanitize(test.in); got != test.want {
				t.Errorf("sanitize(%q) = %q, want %q", test.in, got, test.want)
			}
		})
	}
}

func TestBuildVersion(t *testing.T) {
	prev := version
	t.Cleanup(func() { version = prev })

	version = "v1.2.3"
	if got := buildVersion(); got != version {
		t.Errorf("buildVersion() = %q, want %q", got, version)
	}

	// Without the ldflags stamp the module version is used; the test binary
	// reports "(devel)", so this falls through to the placeholder.
	version = ""
	if got := buildVersion(); got != "dev" {
		t.Errorf("buildVersion() = %q, want %q", got, "dev")
	}
}

func TestIsPseudoVersion(t *testing.T) {
	tests := []struct {
		in   string
		want bool
	}{
		{"v1.0.1-0.20260802153727-4e554ea9e4d5", true},
		{"v1.0.1-0.20260802153727-4e554ea9e4d5+dirty", true},
		{"v0.0.0-20260802153727-4e554ea9e4d5", true},
		{"v1.0.0", false},
		{"v1.0.0+dirty", false},
		{"v1.0.0-rc.1", false},
		{"v1.0.0-0.notatimestamp-4e554ea9e4d5", false},
		{"dev", false},
	}
	for _, test := range tests {
		t.Run(test.in, func(t *testing.T) {
			if got := isPseudoVersion(test.in); got != test.want {
				t.Errorf("isPseudoVersion(%q) = %v, want %v", test.in, got, test.want)
			}
		})
	}
}

func TestAnsi(t *testing.T) {
	tests := []struct {
		name     string
		useColor bool
		want     string
	}{
		{"enabled", true, "\x1b[36mtext\x1b[0m"},
		{"disabled", false, "text"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			prev := useColor
			useColor = test.useColor
			t.Cleanup(func() { useColor = prev })

			if got := cyan("text"); got != test.want {
				t.Errorf("cyan(%q) = %q, want %q", "text", got, test.want)
			}
		})
	}
}

func TestServer(t *testing.T) {
	plain(t)

	server := httptest.NewServer(http.HandlerFunc(handler))
	t.Cleanup(server.Close)

	output := capture(t, func() {
		resp, err := http.Post(server.URL+"/hook?id=42", "application/json", strings.NewReader(`{"event":"ping"}`))
		if err != nil {
			t.Fatalf("request failed: %v", err)
		}
		defer resp.Body.Close()

		body, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatalf("cannot read response: %v", err)
		}
		if got, want := string(body), "OK\n"; got != want {
			t.Errorf("body = %q, want %q", got, want)
		}
		// Wait for the handler to return so that its output is fully captured.
		server.Close()
	})

	host := strings.TrimPrefix(server.URL, "http://")
	for _, want := range []string{
		"Method:   POST\n",
		"URL:      http://" + host + "/hook?id=42\n",
		"Protocol: HTTP/1.1\n",
		"--- Body (16 bytes) ---\n" + `{"event":"ping"}` + "\n",
	} {
		if !strings.Contains(output, want) {
			t.Errorf("output does not contain %q:\n%s", want, output)
		}
	}
	// Header names are padded, so the exact spacing depends on the widest name.
	if !regexp.MustCompile(`(?m)^Content-Type: +application/json$`).MatchString(output) {
		t.Errorf("output does not contain the Content-Type header:\n%s", output)
	}
}

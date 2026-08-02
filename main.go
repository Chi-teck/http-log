package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"runtime/debug"
	"sort"
	"strings"
	"sync"
	"text/template"
	"time"

	"github.com/spf13/pflag"
)

const timeLayout = "2006-01-02 15:04:05"

// bodyLimit caps how much of a request body is read and printed.
const bodyLimit = 1 << 20

// version is stamped into release builds with -ldflags "-X main.version=…".
var version string

// isPseudoVersion reports whether v was derived from a commit rather than from
// a tag, as in v1.0.1-0.20260802153727-4e554ea9e4d5.
func isPseudoVersion(v string) bool {
	parts := strings.Split(strings.TrimSuffix(v, "+dirty"), "-")
	if len(parts) < 3 {
		return false
	}
	// The timestamp is the last dot-separated field of the middle part, which
	// carries a "0." or "<pre>.0." prefix when the commit follows a tag.
	stamp := parts[len(parts)-2]
	if i := strings.LastIndex(stamp, "."); i >= 0 {
		stamp = stamp[i+1:]
	}
	if len(stamp) != 14 { // YYYYMMDDHHMMSS
		return false
	}
	return strings.IndexFunc(stamp, func(r rune) bool { return r < '0' || r > '9' }) < 0
}

// buildVersion reports the release version, falling back to the module version
// recorded by `go install` and finally to "dev" for an untagged build.
func buildVersion() string {
	if version != "" {
		return version
	}
	// A binary from `go install pkg@v1.2.3` carries the module version. A
	// plain `go build` reports "(devel)" or a pseudo-version, neither of
	// which is worth printing.
	if info, ok := debug.ReadBuildInfo(); ok {
		if v := info.Main.Version; v != "" && v != "(devel)" && !isPseudoVersion(v) {
			return v
		}
	}
	return "dev"
}

const tmplSource = `
{{- yellow "--- General ---" }}
{{ cyan "Date" }}:     {{ .Date }}
{{ cyan "Method" }}:   {{ .Method }}
{{ cyan "URL" }}:      {{ .Scheme }}://{{ .Host }}{{ .RequestURI }}
{{ cyan "Protocol" }}: {{ .Protocol }}
{{ cyan "Remote" }}:   {{ .Remote }}

{{ yellow "--- Headers ---" }}
{{ range .Headers }}{{ cyan .Name }}:{{ .Pad }} {{ .Value }}
{{ end -}}
{{ if .BodyInfo }}
{{ yellow (printf "--- Body (%s) ---" .BodyInfo) }}
{{ .Body }}
{{ end -}}
————————————————————————————————————————————————————————————
`

type header struct {
	Name  string
	Value string
	Pad   string
}

type tmplContext struct {
	Date       string
	Method     string
	Scheme     string
	Host       string
	RequestURI string
	Protocol   string
	Remote     string
	Headers    []header
	Body       string
	BodyInfo   string
}

// outMu guards stdout so that concurrent requests cannot interleave.
var (
	outMu  sync.Mutex
	stdout io.Writer = os.Stdout
)

var useColor = func() bool {
	if _, ok := os.LookupEnv("NO_COLOR"); ok {
		return false
	}
	fi, err := os.Stdout.Stat()
	return err == nil && fi.Mode()&os.ModeCharDevice != 0
}()

func ansi(code string) func(string) string {
	return func(s string) string {
		if !useColor {
			return s
		}
		return "\x1b[" + code + "m" + s + "\x1b[0m"
	}
}

var (
	cyan   = ansi("36")
	yellow = ansi("33")
)

var tmpl = template.Must(
	template.
		New("output").
		Funcs(template.FuncMap{
			"cyan":   cyan,
			"yellow": yellow,
		}).
		Parse(tmplSource),
)

// sanitize makes untrusted request data safe to print: control characters are
// replaced with visible placeholders so that a request cannot drive the
// terminal with escape sequences.
func sanitize(s string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r == '\n' || r == '\t':
			return r
		case r == '\r':
			// Dropped rather than shown, so that CRLF bodies stay readable.
			return -1
		case r < 0x20:
			return 0x2400 + r // Control Pictures: ␀ … ␟
		case r == 0x7f:
			return '␡'
		case r >= 0x80 && r <= 0x9f:
			return '�' // C1 controls have no picture.
		default:
			return r
		}
	}, s)
}

//goland:noinspection GoUnhandledErrorResult
func handler(w http.ResponseWriter, r *http.Request) {
	var b strings.Builder

	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}

	keys := make([]string, 0, len(r.Header))
	for k := range r.Header {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	nameWidth := 0
	for _, k := range keys {
		if len(k) > nameWidth {
			nameWidth = len(k)
		}
	}
	headers := make([]header, 0, len(keys))
	for _, k := range keys {
		headers = append(headers, header{
			Name:  k,
			Value: sanitize(strings.Join(r.Header[k], ", ")),
			Pad:   strings.Repeat(" ", nameWidth-len(k)),
		})
	}

	// Reading one byte past the limit is what tells us the body was truncated.
	body, readErr := io.ReadAll(io.LimitReader(r.Body, bodyLimit+1))
	truncated := len(body) > bodyLimit
	if truncated {
		body = body[:bodyLimit]
	}

	var bodyInfo string
	switch {
	case truncated:
		bodyInfo = fmt.Sprintf("%d bytes, truncated", len(body))
	case readErr != nil:
		bodyInfo = fmt.Sprintf("%d bytes, read error: %v", len(body), readErr)
	case len(body) > 0:
		bodyInfo = fmt.Sprintf("%d bytes", len(body))
	}

	ctx := tmplContext{
		Date:       time.Now().Format(timeLayout),
		Method:     r.Method,
		Scheme:     scheme,
		Host:       sanitize(r.Host),
		RequestURI: r.URL.RequestURI(),
		Protocol:   r.Proto,
		Remote:     r.RemoteAddr,
		Headers:    headers,
		Body:       sanitize(string(body)),
		BodyInfo:   bodyInfo,
	}

	if err := tmpl.Execute(&b, ctx); err != nil {
		log.Printf("cannot render request: %v", err)
	}

	outMu.Lock()
	fmt.Fprint(stdout, b.String())
	outMu.Unlock()

	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	fmt.Fprintln(w, "OK")
}

func main() {
	// No shorthands: that leaves -h to pflag, which uses it for --help.
	host := pflag.String("host", "localhost", "host/interface to bind to (empty = all interfaces)")
	port := pflag.Int("port", 8888, "port to listen on (0 = pick a free port)")
	showVersion := pflag.Bool("version", false, "print the version and exit")
	pflag.Parse()

	log.SetFlags(0)

	if *showVersion {
		fmt.Fprintf(stdout, "http-log %s\n", buildVersion())
		return
	}

	address := fmt.Sprintf("%s:%d", *host, *port)
	server := &http.Server{
		Handler:           http.HandlerFunc(handler),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	var lc net.ListenConfig
	listener, err := lc.Listen(context.Background(), "tcp", address)
	if err != nil {
		log.Fatalf("cannot listen on %s: %v", address, err)
	}

	log.Printf("Listening on http://%s", listener.Addr())
	log.Println(strings.Repeat("—", 60))

	if err := server.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatalf("server failed: %v", err)
	}
}

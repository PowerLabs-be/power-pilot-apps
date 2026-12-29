package app

import (
	"crypto/sha256"
	"embed"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"html/template"
	"io"
	"log"
	"net/http"
	"path"
	"strconv"
	"strings"
	"time"
)

//go:embed page
var pageFiles embed.FS

//go:embed page/style.css
var style string

var (
	page = template.Must(template.New("page.html").Funcs(template.FuncMap{
		"args":  func(args ...any) []any { return args },
		"first": func(n int, log []entry) []entry { return log[:min(n, len(log))] },
		"after": func(n int, log []entry) []entry { return log[min(n, len(log)):] },
	}).ParseFS(pageFiles, "page/page.html"))
	languages = readLanguages()
	// No scripts, nothing from elsewhere, and only this style. Core shows the page
	// in a frame of the same site
	policy = fmt.Sprintf("default-src 'none'; style-src 'sha256-%s'; base-uri 'none'; form-action 'none'; frame-ancestors 'self'",
		base64.StdEncoding.EncodeToString(sha(style)))
)

func sha(text string) []byte {
	sum := sha256.Sum256([]byte(text))
	return sum[:]
}

func readLanguages() map[string]map[string]string {
	all := map[string]map[string]string{}
	files, err := pageFiles.ReadDir("page")
	if err != nil {
		panic(err)
	}
	for _, file := range files {
		language, isText := strings.CutSuffix(file.Name(), ".json")
		if !isText {
			continue
		}
		data, err := pageFiles.ReadFile(path.Join("page", file.Name()))
		if err != nil {
			panic(err)
		}
		var texts map[string]string
		if err := json.Unmarshal(data, &texts); err != nil {
			panic(file.Name() + ": " + err.Error())
		}
		all[language] = texts
	}
	return all
}

// language picks the best of our languages from what the browser asks for.
func language(accept string) string {
	best, bestWeight := "en", 0.0
	for _, part := range strings.Split(accept, ",") {
		tag, parameter, _ := strings.Cut(strings.TrimSpace(part), ";")
		weight := 1.0
		if q, found := strings.CutPrefix(strings.TrimSpace(parameter), "q="); found {
			weight, _ = strconv.ParseFloat(q, 64)
		}
		short, _, _ := strings.Cut(strings.ToLower(tag), "-")
		if languages[short] != nil && weight > bestWeight {
			best, bestWeight = short, weight
		}
	}
	return best
}

// summary is what the page and status.json show. Everything on the device can
// read it, so there may be no secret in it.
type summary struct {
	ID         string            `json:"id"`
	Version    string            `json:"version"`
	Starting   bool              `json:"starting"`
	Problems   []string          `json:"problems"`  // the names after problem_ in the texts
	Repairing  map[string]string `json:"repairing"` // by problem, the text that says whether we repair it
	Repair     bool              `json:"repair"`
	Phone      bool              `json:"phone_home"`
	Access     bool              `json:"remote_access"`
	Operators  []string          `json:"operators"`
	Sent       string            `json:"last_message"`
	SentAt     time.Time         `json:"last_message_at,omitzero"`
	SentFailed bool              `json:"last_message_failed"`
	Log        []entry           `json:"log"`
}

func (a *app) summary() summary {
	v, call := a.look(), a.lastCall()
	s := summary{
		ID: a.id, Version: a.Version, Starting: v.at.IsZero(),
		Problems: []string{},
		Repair:   a.options.Repair, Phone: a.options.PhoneHome, Access: a.options.RemoteAccess,
		Sent: call.text, SentAt: call.at, SentFailed: call.err != nil,
		Log: a.journal.newest(),
	}
	for _, operator := range a.operators {
		s.Operators = append(s.Operators, operator.Name)
	}
	if s.Starting {
		return s
	}
	problem := func(is bool, name string) {
		if is {
			s.Problems = append(s.Problems, name)
		}
	}
	problem(v.info.State == "", "supervisor")
	problem(!v.coreUp && !v.held(), "core")
	problem(!v.coreUp && v.held(), "hold")
	problem(a.inSafeMode(), "safe")
	down := a.message("", 0).TunnelDown()
	problem(down && v.tunnel.State != "stopped", "tunnel")
	problem(down && v.tunnel.State == "stopped", "stopped")
	problem(call.err != nil, "service")

	a.mu.Lock()
	done := a.state.Repairs
	a.mu.Unlock()
	repairing := func(possible bool) string {
		switch {
		case !a.options.Repair:
			return "repairs_not"
		case !possible:
			return "repairs_stopped"
		}
		return "repairs"
	}
	// Safe mode is the last step, and takes a while. At first we did not look yet
	starting := len(v.jobs) > 0 || v.at.Before(done.LastAt)
	s.Repairing = map[string]string{
		"core":   repairing(v.core.Boot && v.core.Watchdog && (done.CoreStep < coreGivenUp || starting)),
		"tunnel": repairing(len(done.TunnelRestarts) < tunnelPerDay),
	}
	return s
}

// pages only shows things. There is nothing to click, so nobody can be tricked
// into clicking it.
func (a *app) pages() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		lang := language(r.Header.Get("Accept-Language"))
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Vary", "Accept-Language")
		err := page.Execute(w, struct {
			summary
			Lang  string
			T     map[string]string
			Style template.CSS
		}{a.summary(), lang, languages[lang], template.CSS(style)})
		if err != nil {
			log.Printf("page: %v", err)
		}
	})
	mux.HandleFunc("GET /status.json", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(a.summary())
	})
	mux.HandleFunc("GET /alive", func(w http.ResponseWriter, r *http.Request) {
		if !a.alive(time.Now()) {
			http.Error(w, "stuck", http.StatusServiceUnavailable)
			return
		}
		io.WriteString(w, a.id+"\n")
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Security-Policy", policy)
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Cache-Control", "no-store")
		mux.ServeHTTP(w, r)
	})
}

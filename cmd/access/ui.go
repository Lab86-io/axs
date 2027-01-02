package main

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"embed"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"html"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"rsc.io/qr"

	"github.com/Lab86-io/access/internal/client"
	"github.com/Lab86-io/access/internal/screen"
	"github.com/Lab86-io/access/internal/wire"
)

//go:embed ui
var uiFiles embed.FS

// ui serves every saved host to a browser. Every API call carries a token in a
// header, which other web pages can neither read nor send.
type ui struct {
	token string
	share bool // offer forwarded ports on the address the page was opened at
	br    *bridge

	mu       sync.Mutex
	sessions map[string]*uiSession
	previews map[string]preview
}

type preview struct {
	name string
	b    []byte
	at   time.Time
}

const uiPort = "7433" // with --keep-link

// openPrivately opens a link that holds a secret. As an argument it would be
// visible to every user of this machine.
func openPrivately(link string) error {
	f := filepath.Join(home(), "open.html")
	os.Remove(f)
	page := `<!doctype html><meta charset="utf-8"><title>Access</title><meta http-equiv="refresh" content="0;url=` + html.EscapeString(link) + `">`
	if err := os.WriteFile(f, []byte(page), 0o600); err != nil {
		return err
	}
	time.AfterFunc(time.Minute, func() { os.Remove(f) })
	return openLocal(f)
}

// uiToken returns the secret for this run, or with keep, the same one as last
// time. The port of a kept link is noted, so that nothing else is served there.
func uiToken(keep bool, port string) (string, error) {
	if !keep {
		return rand.Text(), nil
	}
	if err := os.MkdirAll(home(), 0o700); err != nil {
		return "", err
	}
	if !reserved(port) {
		f, err := os.OpenFile(filepath.Join(home(), "ui-ports"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		if err != nil {
			return "", err
		}
		fmt.Fprintln(f, port)
		if err := f.Close(); err != nil {
			return "", err
		}
	}
	file := filepath.Join(home(), "ui-token")
	if b, _ := os.ReadFile(file); len(b) >= 20 {
		return strings.TrimSpace(string(b)), nil
	}
	t := rand.Text()
	return t, os.WriteFile(file, []byte(t), 0o600)
}

func cmdUI(ctx context.Context, f *flag.FlagSet, in []string) {
	listen := f.String("listen", "127.0.0.1", "")
	keep := f.Bool("keep-link", false, "")
	showQR := f.Bool("qr", false, "")
	noOpen := f.Bool("no-open", false, "")
	share := f.Bool("share-ports", false, "")
	parse(f, in)
	if _, _, err := net.SplitHostPort(*listen); err != nil { // no port given
		port := "0"
		if *keep {
			port = uiPort
		}
		*listen = net.JoinHostPort(strings.Trim(*listen, "[]"), port)
	}
	l, err := net.Listen("tcp", *listen)
	if err != nil {
		die(err)
	}
	host, port, _ := net.SplitHostPort(l.Addr().String())
	token, err := uiToken(*keep, port)
	if err != nil {
		die(err)
	}
	u := &ui{token: token, share: *share, br: &bridge{clients: map[string]*client.Client{}},
		sessions: map[string]*uiSession{}, previews: map[string]preview{}}
	ip := net.ParseIP(host)
	if ip.IsUnspecified() {
		host = "localhost"
		if *showQR {
			host = outward()
		}
	}
	link := "http://" + net.JoinHostPort(host, port) + "/#"
	if *keep {
		link += "keep." // the page then remembers it after the tab closes
	}
	link += u.token
	if *showQR {
		if ip.IsLoopback() {
			fmt.Fprintln(os.Stderr, "access: a phone cannot reach this address; add --listen with this machine's Tailscale or network address")
		}
		if c, err := qr.Encode(link, qr.L); err == nil {
			fmt.Print(qrText(c))
		}
	}
	fmt.Println(link)
	if !ip.IsLoopback() {
		fmt.Fprintln(os.Stderr, "access: whoever has this link controls your machines. It is plain HTTP, so only use it on a network you trust, such as Tailscale.")
	}
	if !*noOpen && !*showQR {
		openPrivately(link)
	}
	srv := &http.Server{Handler: u.handler(), ReadHeaderTimeout: 10 * time.Second}
	die(srv.Serve(l))
}

// outward is the address other machines would most likely use for this one.
// Connecting a UDP socket sends nothing.
func outward() string {
	c, err := net.Dial("udp", "192.0.2.1:9")
	if err != nil {
		return "localhost"
	}
	defer c.Close()
	return c.LocalAddr().(*net.UDPAddr).IP.String()
}

// qrText draws two rows of the code per line, dark on light in any theme.
func qrText(c *qr.Code) string {
	var b strings.Builder
	const quiet = 2
	for y := -quiet; y < c.Size+quiet; y += 2 {
		b.WriteString("\x1b[38;5;16;48;5;231m")
		for x := -quiet; x < c.Size+quiet; x++ {
			b.WriteString([]string{" ", "▀", "▄", "█"}[btoi(c.Black(x, y))|btoi(c.Black(x, y+1))<<1])
		}
		b.WriteString("\x1b[0m\n")
	}
	return b.String()
}

func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}

func (u *ui) handler() http.Handler {
	static, _ := fs.Sub(uiFiles, "ui")
	files := http.FileServerFS(static)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /", func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self' 'unsafe-inline'; connect-src 'self'; img-src 'self' blob: data:; frame-src 'self'; manifest-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Cache-Control", "no-cache")
		files.ServeHTTP(w, r)
	})
	// Previews come from remote hosts. The sandbox gives them an origin of their
	// own, so their scripts cannot reach this page or its token.
	mux.HandleFunc("GET /preview/{id}/{name}", func(w http.ResponseWriter, r *http.Request) {
		u.mu.Lock()
		p, ok := u.previews[r.PathValue("id")]
		u.mu.Unlock()
		if !ok || r.PathValue("name") != p.name {
			http.NotFound(w, r)
			return
		}
		h := w.Header()
		if p.name != "file.pdf" { // browsers refuse to show a sandboxed PDF, and isolate PDFs themselves
			h.Set("Content-Security-Policy", "sandbox allow-scripts allow-forms allow-popups; default-src * data: blob: 'unsafe-inline' 'unsafe-eval'")
		}
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Cache-Control", "no-store")
		http.ServeContent(w, r, p.name, p.at, strings.NewReader(string(p.b)))
	})
	api := func(pattern string, f func(w http.ResponseWriter, r *http.Request) (any, error)) {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
			if subtle.ConstantTimeCompare([]byte(tok), []byte(u.token)) != 1 {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			v, err := f(w, r)
			if v == nil && err == nil {
				return // already written
			}
			w.Header().Set("Content-Type", "application/json")
			if err != nil {
				w.WriteHeader(http.StatusBadRequest)
				v = map[string]any{"error": asError(err)}
			}
			b, _ := wire.Marshal(v)
			w.Write(b)
		})
	}
	api("GET /api/hosts", func(http.ResponseWriter, *http.Request) (any, error) {
		_, err := loadHosts()
		go u.br.near.look(context.Background(), searchLimit) // shows up in the next refresh
		return obj{"hosts": u.br.near.hosts()}, err
	})
	api("GET /api/jobs", u.jobs)
	api("POST /api/live", u.live)
	api("POST /api/input", u.input)
	api("POST /api/upload", u.upload)
	api("POST /api/show", u.show)
	api("POST /api/stop", func(_ http.ResponseWriter, r *http.Request) (any, error) {
		var q struct{ Host, Job string }
		if err := body(r, &q); err != nil {
			return nil, err
		}
		c, err := u.br.client(q.Host)
		if err != nil {
			return nil, err
		}
		var out wire.JobResult
		return &out, c.Call(r.Context(), "job.signal", wire.JobParams{Job: q.Job, Signal: "HUP"}, 0, nil, &out, nil)
	})
	api("GET /api/image", func(w http.ResponseWriter, r *http.Request) (any, error) {
		s, err := u.session(r.URL.Query().Get("sid"))
		if err != nil {
			return nil, err
		}
		b, err := s.l.Image(r.Context(), r.URL.Query().Get("id"))
		if err != nil {
			return nil, err
		}
		w.Header().Set("Content-Type", "image/png")
		w.Write(b)
		return nil, nil
	})
	return mux
}

func body(r *http.Request, v any) error {
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(v); err != nil {
		return wire.Refuse("bad_request", "%v", err)
	}
	return nil
}

func (u *ui) jobs(_ http.ResponseWriter, r *http.Request) (any, error) {
	c, err := u.br.client(r.URL.Query().Get("host"))
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
	defer cancel()
	js := []wire.JobResult{}
	if err := c.Call(ctx, "job.list", struct{}{}, 0, nil, &js, nil); err != nil {
		return nil, err
	}
	return obj{"jobs": js}, nil
}

// uiSession is one terminal open in one browser tab.
type uiSession struct {
	l    *client.Live
	c    *client.Client
	show *shower

	stream context.CancelFunc // ends the request that is drawing this terminal
	idle   *time.Timer        // closes the terminal once no browser has it

	mu    sync.Mutex
	guess screen.Predictor
	seen  int64 // number of the last input request, so a repeat is ignored
}

func (u *ui) session(sid string) (*uiSession, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if s := u.sessions[sid]; s != nil {
		return s, nil
	}
	return nil, wire.Refuse("no_session", "that terminal is not open here any more")
}

// uiRow is a row as runs of text that share a style.
type uiRun struct {
	T string `json:"t"`
	F uint32 `json:"f,omitempty"`
	B uint32 `json:"b,omitempty"`
	U uint32 `json:"u,omitempty"`
	A uint16 `json:"a,omitempty"`
	L string `json:"l,omitempty"`
	W int    `json:"w,omitempty"` // columns, where the text is not one per character
}

func runs(r *screen.Row) []uiRun {
	out := []uiRun{}
	var last screen.Style
	for i, c := range r.Cells {
		if c.W == 0 {
			continue
		}
		odd := c.W != 1 || len([]rune(c.S)) != 1
		if n := len(out) - 1; i > 0 && !odd && out[n].W == 0 && c.St == last {
			out[n].T += c.S
			continue
		}
		x := uiRun{T: c.S, F: uint32(c.St.Fg), B: uint32(c.St.Bg), U: uint32(c.St.Ul), A: c.St.Attrs, L: c.St.Link}
		if odd {
			x.W = int(c.W)
		}
		out = append(out, x)
		last = c.St
	}
	for n := len(out) - 1; n >= 0 && out[n].B == 0 && out[n].A == 0 && out[n].W == 0; n-- { // trailing blanks
		if out[n].T = strings.TrimRight(out[n].T, " "); out[n].T != "" {
			break
		}
		out = out[:n]
	}
	return out
}

func (u *ui) live(w http.ResponseWriter, r *http.Request) (any, error) {
	var q struct {
		Sid, Host, Job, Run string
		Cols, Rows          uint16
	}
	if err := body(r, &q); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	// A browser that lost its connection picks the same terminal up again.
	u.mu.Lock()
	s := u.sessions[q.Sid]
	if s != nil {
		s.stream()
		s.stream = cancel
		s.idle.Stop()
	}
	u.mu.Unlock()
	if s != nil {
		return u.draw(ctx, w, s, q.Sid)
	}
	addr, h, err := lookup(q.Host)
	if err != nil {
		return nil, err
	}
	size := wire.PTY{Rows: min(max(q.Rows, 2), 500), Cols: min(max(q.Cols, 10), 500)}
	var p *wire.ExecParams
	if q.Job == "" {
		p = &wire.ExecParams{Script: q.Run, PTY: &size}
	}
	c := dialEntry(addr, h) // its own connection, so a slow terminal holds up nothing else
	life, end := context.WithCancel(context.Background())
	l, err := c.Live(life, p, q.Job, size)
	if err != nil {
		end()
		return nil, err
	}
	s = &uiSession{l: l, c: c, show: newShower(c), stream: cancel}
	s.show.ctx = life
	sid := rand.Text()
	s.idle = time.AfterFunc(time.Hour, func() {
		u.mu.Lock()
		delete(u.sessions, sid)
		u.mu.Unlock()
		end()
		l.Close()
		c.Close()
	})
	s.idle.Stop()
	u.mu.Lock()
	u.sessions[sid] = s
	u.mu.Unlock()
	return u.draw(ctx, w, s, sid)
}

// draw streams the terminal to one browser, one JSON object per line.
func (u *ui) draw(ctx context.Context, w http.ResponseWriter, s *uiSession, sid string) (any, error) {
	l := s.l
	defer func() {
		u.mu.Lock()
		defer u.mu.Unlock()
		if ctx.Err() == nil { // the job ended
			s.idle.Reset(time.Second)
		} else {
			s.idle.Reset(time.Minute)
		}
	}()
	w.Header().Set("Content-Type", "application/x-ndjson")
	w.Header().Set("Cache-Control", "no-store")
	flush := http.NewResponseController(w)
	send := func(v any) bool {
		b, _ := wire.Marshal(v)
		if _, err := w.Write(append(b, '\n')); err != nil {
			return false
		}
		return flush.Flush() == nil
	}
	if !send(obj{"sid": sid, "job": l.Job()}) {
		return nil, nil
	}
	var shown *screen.State
	var link client.Status
	var beat time.Time
	paint := func() bool {
		st, echo, now := l.View()
		s.mu.Lock()
		s.guess.Judge(st, echo)
		rtt := now.RTT
		if !now.Online {
			rtt = time.Hour
		}
		view := s.guess.Overlay(st, rtt)
		s.mu.Unlock()
		out := obj{}
		if hist, skipped := l.History(); len(hist) > 0 || skipped > 0 {
			lines := [][]uiRun{}
			for _, x := range hist {
				lines = append(lines, runs(x))
			}
			out["hist"], out["skipped"] = lines, skipped
		}
		if shown == nil || !shown.Equal(view) {
			rows := map[string][]uiRun{}
			for i, x := range view.Rows {
				if shown == nil || i >= len(shown.Rows) || shown.W != view.W || shown.Rows[i] != x {
					rows[strconv.Itoa(i)] = runs(x)
				}
			}
			out["w"], out["h"], out["x"], out["y"] = view.W, view.H, view.X, view.Y
			out["rows"], out["title"], out["modes"], out["images"] = rows, view.Title, view.Modes, view.Images
			if shown != nil && view.Bell > shown.Bell {
				out["bell"] = true
			}
			shown = view
		}
		if now.Online != link.Online || now.Unsent != link.Unsent && !now.Online || time.Since(beat) > 2*time.Second {
			out["online"], out["rtt"], out["proto"], out["since"] = now.Online, now.RTT.Milliseconds(), now.Proto, int(now.Since.Seconds())
			beat = time.Now()
		}
		link = now
		return len(out) == 0 || send(out)
	}
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		if !paint() {
			return nil, nil
		}
		select {
		case <-ctx.Done():
			return nil, nil
		case <-l.Done():
			paint()
			res, err := l.Result()
			if err != nil {
				send(obj{"error": asError(err)})
			} else {
				send(obj{"exit": res})
			}
			return nil, nil
		case <-l.Updated():
			time.Sleep(8 * time.Millisecond) // browsers draw at most every 8 to 16 ms
		case <-tick.C:
		case e := <-l.Events():
			switch e.Kind {
			case "clipboard":
				send(obj{"clipboard": string(e.Data)})
			case "notify", "show":
				send(obj{e.Kind: screen.Printable(e.Text, 2000)})
			}
		}
	}
}

func (u *ui) input(_ http.ResponseWriter, r *http.Request) (any, error) {
	var q struct {
		Sid        string
		N          int64
		Text       string
		Keys       []string
		Paste      bool
		Cols, Rows uint16
	}
	if err := body(r, &q); err != nil {
		return nil, err
	}
	s, err := u.session(q.Sid)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if q.N <= s.seen {
		return obj{}, nil // the browser sent it again because our answer was lost
	}
	st, _, _ := s.l.View()
	text := q.Text
	if q.Paste {
		text = strings.ReplaceAll(strings.ReplaceAll(text, "\r\n", "\r"), "\n", "\r")
		if st.Modes&screen.ModePaste != 0 {
			text = "\x1b[200~" + strings.ReplaceAll(text, "\x1b", "") + "\x1b[201~"
		}
	}
	for _, k := range q.Keys {
		b, ok := screen.KeySeq(k, st.Modes&screen.ModeAppCursor != 0)
		if !ok {
			return nil, wire.Refuse("bad_request", "unknown key %q", k)
		}
		text += b
	}
	s.seen = q.N
	if q.Cols > 0 && q.Rows > 0 {
		s.l.Resize(wire.PTY{Rows: min(max(q.Rows, 2), 500), Cols: min(max(q.Cols, 10), 500)})
	}
	if text != "" {
		s.guess.Input(st, []byte(text), s.l.Input([]byte(text)))
	}
	return obj{}, nil
}

func (u *ui) upload(_ http.ResponseWriter, r *http.Request) (any, error) {
	s, err := u.session(r.URL.Query().Get("sid"))
	if err != nil {
		return nil, err
	}
	b, err := io.ReadAll(io.LimitReader(r.Body, 64<<20+1))
	if err != nil {
		return nil, err
	}
	name := path.Base("/" + r.URL.Query().Get("name"))
	p, err := upload(r.Context(), s.c, name, b)
	return obj{"path": p}, err
}

// show prepares a remote file or link for the browser that asked.
func (u *ui) show(_ http.ResponseWriter, r *http.Request) (any, error) {
	var q struct{ Sid, Target string }
	if err := body(r, &q); err != nil {
		return nil, err
	}
	s, err := u.session(q.Sid)
	if err != nil {
		return nil, err
	}
	if isURL(q.Target) {
		t, err := url.Parse(q.Target)
		if err != nil {
			return nil, err
		}
		local, _, _ := net.SplitHostPort(r.Context().Value(http.LocalAddrContextKey).(net.Addr).String())
		if net.ParseIP(local).IsLoopback() {
			at, err := s.show.localURL(q.Target)
			return obj{"link": at}, err
		}
		if !loopback(t.Hostname()) {
			return obj{"link": q.Target}, nil
		}
		if !u.share {
			return nil, errors.New("that is a port on the host; restart with access ui --share-ports to reach it from other devices")
		}
		port := t.Port()
		if port == "" {
			port = map[string]string{"http": "80", "https": "443"}[t.Scheme]
		}
		l, err := net.Listen("tcp", net.JoinHostPort(local, "0"))
		if err != nil {
			return nil, err
		}
		go serveForward(s.show.ctx, s.c, l, fixed(net.JoinHostPort("localhost", port)), nil)
		t.Host = l.Addr().String()
		return obj{"link": t.String()}, nil
	}
	var st wire.FSResult
	if err := s.c.Call(r.Context(), "fs.stat", wire.FSParams{Path: q.Target}, 0, nil, &st, nil); err != nil {
		return nil, err
	}
	if st.Size > 64<<20 {
		return nil, errors.New("larger than 64 MB")
	}
	data, err := s.c.Fetch(r.Context(), "fs.read", wire.FSParams{Path: q.Target}, nil, 64<<20)
	if err != nil {
		return nil, err
	}
	name := path.Base(strings.ReplaceAll(q.Target, `\`, "/"))
	ext := strings.ToLower(path.Ext(name))
	served := "file" + ext
	if page, raw := viewer(name, data); raw == "" && ext != ".html" && ext != ".htm" {
		served, data = "file.html", []byte(page) // text, wrapped in a page
	} else if raw == "file.bin" {
		return nil, errors.New("this type cannot be shown here")
	}
	id := rand.Text()
	u.mu.Lock()
	defer u.mu.Unlock()
	for k, p := range u.previews {
		if time.Since(p.at) > 10*time.Minute || len(u.previews) > 8 {
			delete(u.previews, k)
		}
	}
	u.previews[id] = preview{served, data, time.Now()}
	if ext == ".pdf" {
		return obj{"file": "/preview/" + id + "/" + served, "name": name}, nil
	}
	return obj{"frame": "/preview/" + id + "/" + served, "name": name}, nil
}

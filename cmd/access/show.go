package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"flag"
	"fmt"
	"html"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/Lab86-io/access/internal/client"
	"github.com/Lab86-io/access/internal/wire"
)

// cmdShow runs on the host. It asks whoever is viewing this terminal to open a
// file or link on their machine.
func cmdShow(fs *flag.FlagSet, in []string) {
	a := parse(fs, in)
	a.need(1, "show FILE|URL")
	tok := os.Getenv("ACCESS_SHOW")
	if tok == "" {
		die(errors.New("access show works inside a terminal opened with access"))
	}
	target := a.pos[0]
	if !isURL(target) {
		p, err := filepath.Abs(target)
		if err != nil {
			die(err)
		}
		if st, err := os.Stat(p); err != nil {
			die(err)
		} else if !st.Mode().IsRegular() {
			die(fmt.Errorf("%s is not a file", p))
		}
		target = p
	}
	if strings.ContainsFunc(target, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
		die(errors.New("that name contains control characters"))
	}
	f, err := openTTY()
	if err != nil {
		die(err)
	}
	defer f.Close()
	fmt.Fprintf(f, "\x1b]7422;show;%s;%s\x07", tok, target)
}

func isURL(s string) bool {
	return strings.HasPrefix(s, "http://") || strings.HasPrefix(s, "https://")
}

// shower opens what remote programs ask to show. Files are copied and rendered
// from this machine. Links to the host's own ports are tunnelled first.
//
// A hostile host can ask for anything here, so a port of ours is a different
// one from the host's, except where a login needs the same number.
type shower struct {
	c   *client.Client
	ctx context.Context

	mu    sync.Mutex
	ports map[string]string // remote address to local address
	last  time.Time
}

func newShower(c *client.Client) *shower {
	return &shower{c: c, ctx: context.Background(), ports: map[string]string{}}
}

func (s *shower) show(ctx context.Context, target string) error {
	s.mu.Lock()
	soon := time.Since(s.last) < 700*time.Millisecond
	if !soon {
		s.last = time.Now()
	}
	s.mu.Unlock()
	if soon {
		return errors.New("too many requests to open things")
	}
	if isURL(target) {
		u, err := s.localURL(target)
		if err != nil {
			return err
		}
		return openLocal(u)
	}
	f, err := s.fetch(ctx, target)
	if err != nil {
		return err
	}
	return openLocal(f)
}

func loopback(host string) bool {
	ip := net.ParseIP(host)
	return host == "localhost" || strings.HasSuffix(host, ".localhost") || ip != nil && (ip.IsLoopback() || ip.IsUnspecified())
}

// redirects returns the ports on this machine that a login page would send the
// browser back to.
func redirects(u *url.URL) (ports []string) {
	for _, k := range []string{"redirect_uri", "redirect_url", "callback"} {
		if r, err := url.Parse(u.Query().Get(k)); err == nil && r.Host != "" && loopback(r.Hostname()) {
			ports = append(ports, portOf(r))
		}
	}
	return ports
}

func portOf(u *url.URL) string {
	if p := u.Port(); p != "" {
		return p
	}
	if u.Scheme == "https" {
		return "443"
	}
	return "80"
}

// harmless reports whether a trusted host may open target without asking. A
// login that comes back to a port here could be one the user started here.
func harmless(target string) bool {
	if !isURL(target) {
		return true
	}
	u, err := url.Parse(target)
	return err == nil && len(redirects(u)) == 0
}

// reserved is a port that access ui uses or once used. A browser may still hold
// its token for that address, so nothing of a host's may appear there.
func reserved(port string) bool {
	if port == uiPort {
		return true
	}
	b, _ := os.ReadFile(filepath.Join(home(), "ui-ports"))
	return slices.Contains(strings.Fields(string(b)), port)
}

// forward makes a port of the host reachable here.
func (s *shower) forward(port string, exact bool) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	remote, local := net.JoinHostPort("localhost", port), "127.0.0.1:0"
	key := remote
	if exact {
		if reserved(port) {
			return "", errors.New("that port belongs to access ui")
		}
		key, local = "="+remote, net.JoinHostPort("127.0.0.1", port)
	}
	if at := s.ports[key]; at != "" {
		return at, nil
	}
	l, err := net.Listen("tcp", local)
	if err != nil {
		return "", err
	}
	go serveForward(s.ctx, s.c, l, fixed(remote), nil)
	s.ports[key] = l.Addr().String()
	return s.ports[key], nil
}

// localURL rewrites a link so that it works from this machine. A login page
// that will redirect to a port on the host gets that port forwarded as well.
func (s *shower) localURL(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "http" && u.Scheme != "https" || u.Host == "" {
		return "", errors.New("not a web link")
	}
	if loopback(u.Hostname()) {
		at, err := s.forward(portOf(u), false)
		if err != nil {
			return "", err
		}
		_, p, _ := net.SplitHostPort(at)
		u.Host = net.JoinHostPort("localhost", p)
		return u.String(), nil
	}
	for _, p := range redirects(u) {
		if _, err := s.forward(p, true); err != nil {
			return "", fmt.Errorf("the login needs local port %s: %w", p, err)
		}
	}
	return u.String(), nil
}

const maxShow = 256 << 20

// fetch copies a remote file here and returns what to open. Nothing remote is
// ever executed: pages run in a sandboxed frame and unknown types are not opened.
func (s *shower) fetch(ctx context.Context, p string) (string, error) {
	var st wire.FSResult
	if err := s.c.Call(ctx, "fs.stat", wire.FSParams{Path: p}, 0, nil, &st, nil); err != nil {
		return "", err
	}
	if st.Size > maxShow {
		return "", errors.New("larger than 256 MB")
	}
	b, err := s.c.Fetch(ctx, "fs.read", wire.FSParams{Path: p}, nil, maxShow)
	if err != nil {
		return "", err
	}
	dir := filepath.Join(home(), "shown", rand.Text()[:10])
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	name := path.Base(strings.ReplaceAll(p, `\`, "/"))
	page, raw := viewer(name, b)
	if raw != "" {
		if err := os.WriteFile(filepath.Join(dir, raw), b, 0o600); err != nil {
			return "", err
		}
	}
	if page == "" {
		if raw == "file.pdf" {
			return filepath.Join(dir, raw), nil
		}
		return "", fmt.Errorf("no safe way to show this type, so it was only saved to %s", filepath.Join(dir, raw))
	}
	f := filepath.Join(dir, "index.html")
	return f, os.WriteFile(f, []byte(page), 0o600)
}

// viewer wraps a file in a page that can display it. raw is the name to store
// the bytes under when the page refers to them.
func viewer(name string, b []byte) (page, raw string) {
	const head = `<!doctype html><meta charset="utf-8"><meta name="viewport" content="width=device-width"><title>%s</title>` +
		`<style>html,body{margin:0;height:100%%;background:Canvas;color:CanvasText;color-scheme:light dark}` +
		`img,video{display:block;max-width:100%%;margin:auto}iframe{border:0;width:100%%;height:100%%;display:block}` +
		`pre{margin:0;padding:1rem;white-space:pre-wrap;overflow-wrap:anywhere;font:14px/1.5 ui-monospace,monospace}</style>`
	h := fmt.Sprintf(head, html.EscapeString(name))
	switch ext := strings.ToLower(path.Ext(name)); ext {
	case ".html", ".htm":
		// An opaque origin: scripts run, but cannot read local files or cookies.
		return h + `<iframe sandbox="allow-scripts allow-forms allow-popups" srcdoc="` + html.EscapeString(string(b)) + `"></iframe>`, ""
	case ".png", ".jpg", ".jpeg", ".gif", ".webp", ".avif", ".bmp", ".svg", ".ico":
		return h + `<img src="file` + ext + `" alt="` + html.EscapeString(name) + `">`, "file" + ext
	case ".mp4", ".webm", ".mov":
		return h + `<video src="file` + ext + `" controls></video>`, "file" + ext
	case ".pdf":
		return "", "file.pdf"
	}
	if utf8.Valid(b) && !bytes.ContainsRune(b, 0) && len(b) < 8<<20 {
		return h + "<pre>" + html.EscapeString(string(b)) + "</pre>", ""
	}
	return "", "file.bin"
}

// openLocal hands a file or link to the desktop.
func openLocal(target string) error {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", target)
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", target)
	default:
		cmd = exec.Command("xdg-open", target)
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	go cmd.Wait()
	return nil
}

// clipboardPNG returns the clipboard's image, or nil if it holds something else.
func clipboardPNG(ctx context.Context) []byte {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	png := func(b []byte) []byte {
		if bytes.HasPrefix(b, []byte("\x89PNG\r\n")) {
			return b
		}
		return nil
	}
	f := filepath.Join(os.TempDir(), "access-"+rand.Text()+".png")
	defer os.Remove(f)
	switch runtime.GOOS {
	case "darwin":
		exec.CommandContext(ctx, "osascript", "-e", `set d to the clipboard as «class PNGf»`,
			"-e", `set f to open for access POSIX file "`+f+`" with write permission`, "-e", "write d to f", "-e", "close access f").Run()
		b, _ := os.ReadFile(f)
		return png(b)
	case "windows":
		cmd := exec.CommandContext(ctx, "powershell.exe", "-NoProfile", "-STA", "-Command",
			`Add-Type -AssemblyName System.Windows.Forms,System.Drawing; $i=[Windows.Forms.Clipboard]::GetImage(); if ($i) { $i.Save($env:ACCESS_CLIP,[Drawing.Imaging.ImageFormat]::Png) }`)
		cmd.Env = append(os.Environ(), "ACCESS_CLIP="+f)
		cmd.Run()
		b, _ := os.ReadFile(f)
		return png(b)
	}
	for _, c := range [][]string{{"wl-paste", "--no-newline", "--type", "image/png"}, {"xclip", "-selection", "clipboard", "-t", "image/png", "-o"}} {
		if b, err := exec.CommandContext(ctx, c[0], c[1:]...).Output(); err == nil && png(b) != nil {
			return b
		}
	}
	return nil
}

package server

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"time"

	"github.com/Lab86-io/axs/internal/ident"
	"github.com/Lab86-io/axs/internal/link"
	"github.com/Lab86-io/axs/internal/relay"
	"github.com/Lab86-io/axs/internal/wire"
)

// Relaying is the relay that the owner of this machine chose. The command line
// writes it to a file, and a running server follows it.
type Relaying struct {
	Relay string `json:"relay"` // axs:// address, or "off"
}

func relayPath(state string) string { return filepath.Join(state, "relay.json") }

// ReadRelay returns the relay in use, if any. Chosen is false if the owner never
// said whether to use one.
func ReadRelay(state string) (at ident.Address, chosen bool, err error) {
	b, err := os.ReadFile(relayPath(state))
	if errors.Is(err, os.ErrNotExist) {
		return at, false, nil
	}
	var r Relaying
	if err == nil {
		err = ident.StrictJSON(b, &r)
	}
	if err != nil || r.Relay == "off" {
		return at, true, err
	}
	at, err = ident.ParseAddress(r.Relay)
	return at, true, err
}

// WriteRelay turns the relay on, or off if at is nil.
func WriteRelay(state string, at *ident.Address) error {
	r := Relaying{"off"}
	if at != nil {
		r.Relay = at.String()
	}
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(state, 0o700); err != nil {
		return err
	}
	tmp := relayPath(state) + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return rename(tmp, relayPath(state))
}

// RelayBefore is what ResetRelay needs to bring back the choice of now.
func RelayBefore(state string) string {
	switch at, chosen, _ := ReadRelay(state); {
	case at.Key != "":
		return at.String()
	case chosen:
		return "off"
	}
	return "none"
}

// ResetRelay goes back to an earlier choice, or to where nobody had made one.
func ResetRelay(state, before string) {
	if RelayBefore(state) == before {
		return
	}
	switch at, err := ident.ParseAddress(before); {
	case before == "none":
		os.Remove(relayPath(state))
	case before == "off":
		WriteRelay(state, nil)
	case err == nil:
		WriteRelay(state, &at)
	}
}

// ChooseRelay is WriteRelay for a choice that outlives a code which is still open.
func ChooseRelay(state string, at *ident.Address) error {
	if p := LastPairing(state); p != nil && p.By == "" && p.Before != "" {
		p.Before = ""
		if err := p.Write(state); err != nil {
			return err
		}
	}
	return WriteRelay(state, at)
}

const relayCheck = time.Second

// ServeRelay keeps this machine reachable through the chosen relay until ctx
// ends. It notices within a second when the choice changes.
func (s *Server) ServeRelay(ctx context.Context) {
	var now ident.Address
	stop := func() {}
	defer func() { stop() }()
	var seen, bad time.Time
	first := true
	for ctx.Err() == nil {
		cleanUp(s.state)
		var mod time.Time
		if st, err := os.Stat(relayPath(s.state)); err == nil {
			mod = st.ModTime()
		}
		if first || !mod.Equal(seen) {
			at, _, err := ReadRelay(s.state)
			switch {
			case err == nil:
				first, seen = false, mod
				if at != now {
					stop()
					stop, now = s.useRelay(ctx, at), at
				}
			case !mod.Equal(bad): // the next try may work: Windows locks files that change
				bad = mod
				s.logf("relay: %v; still using the last choice", err)
			}
		}
		select {
		case <-ctx.Done():
		case <-time.After(relayCheck):
		}
	}
}

func (s *Server) useRelay(ctx context.Context, at ident.Address) (stop func()) {
	if at.Key == "" {
		return func() {}
	}
	ctx, cancel := context.WithCancel(ctx)
	h := s.relayHost(at)
	h.Serve = func(c link.Conn) {
		s.serveClient(ctx, c, func(c link.Conn) { go h.Meet(ctx, c.RemoteAddr()) })
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for ctx.Err() == nil {
			if err := h.Run(ctx); err != nil {
				s.logf("relay: %v", err)
				time.Sleep(time.Second)
			}
		}
	}()
	return func() { cancel(); <-done }
}

func (s *Server) relayHost(at ident.Address) *relay.Host {
	return &relay.Host{Relay: at, ID: s.id, Reset: s.resetKey("relay\x00"), Logf: s.logf}
}

// reach tells a client that was let in how to find this machine from elsewhere.
func (s *Server) reach() wire.Reach {
	var r wire.Reach
	if at, _, err := ReadRelay(s.state); err == nil && at.Key != "" {
		r.Relay = at.String()
	}
	if s.Where != nil {
		r.At = s.Where()
	}
	return r
}

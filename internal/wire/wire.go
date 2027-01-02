// Package wire defines the Access/0 framing and message types. See SPEC.md.
package wire

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"regexp"
	"strings"
	"unicode/utf8"
)

// Software names this implementation. Releases set it at build time.
var Software = "access/0.7.0"

const (
	Version     = 0
	ALPN        = "access/0"
	DefaultPort = 7422

	MaxFrame   = 1 << 20 // hard cap on any frame payload
	MaxRequest = 1 << 20 // cap on the request frame

	// MaxStrangerRequest applies to keys not listed on the host, including
	// those presenting a grant.
	MaxStrangerRequest = 64 << 10

	// FreshnessMs is how far a request timestamp may drift from server time.
	// It must stay well below the dedupe retention period.
	FreshnessMs = 5 * 60 * 1000
)

// Frame types.
const (
	FRequest byte = 1 // client: JSON Request, always first on a stream
	FEvent   byte = 2 // server: JSON Event
	FStdout  byte = 3 // server: raw bytes
	FStderr  byte = 4 // server: raw bytes
	FStdin   byte = 5 // client: raw bytes; stream FIN is EOF
	FControl byte = 6 // client: JSON Control
	FData    byte = 7 // either: raw file or tunnel bytes
	FHistory byte = 8 // server: scrolled-off lines (job.live)
	FAck     byte = 9 // either: 8-byte count of tunnel bytes received
)

// Datagram kinds. A lost datagram never matters.
const (
	DPing byte = 1 // echoed back as DPong with the same payload
	DPong byte = 2
	DAck  byte = 3 // 8-byte frame tag, 8-byte sequence number
	DKeys byte = 4 // 8-byte frame tag, 8-byte input offset, input; answered with DPong
)

// WriteFrame emits header and payload in one Write so small frames share a packet.
func WriteFrame(w io.Writer, typ byte, p []byte) error {
	if len(p) > MaxFrame {
		return fmt.Errorf("frame too large: %d", len(p))
	}
	b := make([]byte, 5+len(p))
	b[0] = typ
	binary.BigEndian.PutUint32(b[1:], uint32(len(p)))
	copy(b[5:], p)
	_, err := w.Write(b)
	return err
}

// Marshal is json.Marshal without HTML escaping, which would inflate output.
func Marshal(v any) ([]byte, error) {
	var b bytes.Buffer
	e := json.NewEncoder(&b)
	e.SetEscapeHTML(false)
	if err := e.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimRight(b.Bytes(), "\n"), nil
}

func WriteJSON(w io.Writer, typ byte, v any) error {
	b, err := Marshal(v)
	if err != nil {
		return err
	}
	return WriteFrame(w, typ, b)
}

// ReadFrame returns io.EOF only on a clean frame boundary.
func ReadFrame(r io.Reader, max int) (byte, []byte, error) {
	var h [5]byte
	if _, err := io.ReadFull(r, h[:]); err != nil {
		return 0, nil, err
	}
	n := int(binary.BigEndian.Uint32(h[1:]))
	if n > max || n > MaxFrame {
		return 0, nil, fmt.Errorf("frame of %d bytes exceeds limit", n)
	}
	// Announcing much is cheap, so only its start gets room before it is there.
	p := make([]byte, min(n, 4<<10))
	_, err := io.ReadFull(r, p)
	if got := len(p); err == nil && n > got {
		p = append(make([]byte, 0, n), p...)[:n]
		_, err = io.ReadFull(r, p[got:])
	}
	if err != nil {
		if errors.Is(err, io.EOF) {
			err = io.ErrUnexpectedEOF
		}
		return 0, nil, err
	}
	return h[0], p, nil
}

type Request struct {
	V      int             `json:"v"`
	Op     string          `json:"op"`
	ID     string          `json:"id"`
	TS     int64           `json:"ts"` // unix ms
	Grant  string          `json:"grant,omitempty"`
	Params json.RawMessage `json:"params,omitempty"`
}

var idRE = regexp.MustCompile(`^[A-Za-z0-9_-]{16,64}$`)

func ValidID(s string) bool { return idRE.MatchString(s) }

// JobID is deterministic so a client that lost its connection already knows
// which job to ask about.
func JobID(principal, requestID string) string {
	h := sha256.Sum256([]byte("access-job-v0\x00" + principal + "\x00" + requestID))
	return "j" + hex.EncodeToString(h[:10])
}

var jobRE = regexp.MustCompile(`^j[0-9a-f]{20}$`)

func ValidJobID(s string) bool { return jobRE.MatchString(s) }

// Event is every JSON message the server sends.
type Event struct {
	Type   string          `json:"type"` // started | exit | result | error
	Result json.RawMessage `json:"result,omitempty"`
	Error  *Error          `json:"error,omitempty"`
}

// Executed says whether the requested side effect happened.
const (
	ExecNo      = "no"
	ExecYes     = "yes"
	ExecUnknown = "unknown"
)

// Error always answers the question an agent has after a failure:
// did it happen, and may I try again?
type Error struct {
	Code     string `json:"code"`
	Message  string `json:"message"`
	Executed string `json:"executed"`
	Retry    string `json:"retry"` // never | same_id | after_change
	Job      string `json:"job,omitempty"`
}

func (e *Error) Error() string { return e.Code + ": " + e.Message }

// Refuse builds an error for a request that had no effect.
func Refuse(code, format string, a ...any) *Error {
	return &Error{Code: code, Message: fmt.Sprintf(format, a...), Executed: ExecNo, Retry: "after_change"}
}

type PTY struct {
	Rows  uint16 `json:"rows"`
	Cols  uint16 `json:"cols"`
	Term  string `json:"term,omitempty"`
	CellW uint16 `json:"cell_w,omitempty"` // pixels, so programs can size images
	CellH uint16 `json:"cell_h,omitempty"`
	Raw   bool   `json:"raw,omitempty"` // no screen on the host; the caller's terminal interprets the bytes
}

// ExecParams needs argv or script. With a PTY and neither, it starts the
// user's login shell.
type ExecParams struct {
	Argv      []string          `json:"argv,omitempty"`
	Script    string            `json:"script,omitempty"` // run by the login shell, or PowerShell on Windows
	Cwd       string            `json:"cwd,omitempty"`
	Env       map[string]string `json:"env,omitempty"`
	Stdin     bool              `json:"stdin,omitempty"`     // false: /dev/null
	StdinTag  string            `json:"stdin_tag,omitempty"` // client-supplied retry marker for buffered input
	PTY       *PTY              `json:"pty,omitempty"`
	TimeoutMs int64             `json:"timeout_ms,omitempty"` // kill after; 0 = never
	Stream    bool              `json:"stream,omitempty"`     // live frames instead of one result
	View
}

// MaxView is the most that Head and Tail may add up to. It keeps a result under
// MaxFrame.
const MaxView = 64 << 10

// View controls how much a job result returns.
type View struct {
	WaitMs int64 `json:"wait_ms,omitempty"` // return "running" after this long; 0 = until exit
	Head   int   `json:"head,omitempty"`    // bytes
	Tail   int   `json:"tail,omitempty"`
	Clean  bool  `json:"clean,omitempty"` // drop escape codes and overwritten progress lines
}

// ShareParams selects the authenticated reader of one job's snapshots.
type ShareParams struct {
	Job    string `json:"job"`
	Reader string `json:"reader"`
	TTLms  int64  `json:"ttl_ms,omitempty"`
}

type ShareResult struct {
	Job       string `json:"job"`
	ExpiresAt int64  `json:"expires_at"`
}

type ObserveParams struct {
	Job string `json:"job"`
}

type JobParams struct {
	Job       string `json:"job"`
	Signal    string `json:"signal,omitempty"`
	Stream    string `json:"stream,omitempty"` // job.read: stdout | stderr
	Offset    int64  `json:"offset,omitempty"`
	Limit     int64  `json:"limit,omitempty"`
	OffsetOut int64  `json:"offset_out,omitempty"` // job.attach
	OffsetErr int64  `json:"offset_err,omitempty"`

	Input    string   `json:"input,omitempty"`     // job.input: text, typed as is
	Keys     []string `json:"keys,omitempty"`      // job.input: named keys, pressed after input
	SettleMs int64    `json:"settle_ms,omitempty"` // job.input, job.screen: wait for this much quiet
	Image    string   `json:"image,omitempty"`     // job.image
	View
}

// LiveParams joins a terminal's screen. Sending it again after a lost
// connection continues where the viewer left off.
type LiveParams struct {
	Viewer  string          `json:"viewer"`             // names this window; the same across reconnects
	Tag     uint64          `json:"tag"`                // marks this attachment's screen frames
	StartID string          `json:"start_id,omitempty"` // request id under which Start runs once
	Start   json.RawMessage `json:"start,omitempty"`    // ExecParams
	Job     string          `json:"job,omitempty"`      // instead of Start
	Size    *PTY            `json:"size,omitempty"`
	Hist    int64           `json:"hist"`           // next history line wanted; -1 for recent ones
	From    int64           `json:"from,omitempty"` // input bytes confirmed so far
}

// LiveStarted answers job.live.
type LiveStarted struct {
	Job   string `json:"job"`
	Input int64  `json:"input"` // bytes of this viewer's input already typed
}

// LiveExit ends job.live. Seq is the frame that holds the final screen.
type LiveExit struct {
	Seq    uint64     `json:"seq"`
	Result *JobResult `json:"result"`
}

// Request a program made of its terminal: clipboard, notify, or show.
type TermEvent struct {
	Text string `json:"text,omitempty"`
	Data []byte `json:"data,omitempty"`
}

// Screen is a terminal rendered as text.
type Screen struct {
	Job    string     `json:"job"`
	Cols   int        `json:"cols"`
	Rows   int        `json:"rows"`
	Cursor [2]int     `json:"cursor"` // column, row, from 0
	Title  string     `json:"title,omitempty"`
	Text   string     `json:"text"`
	Result *JobResult `json:"result"`
}

// TCPParams opens a tunnelled connection, or picks it up after a drop.
type TCPParams struct {
	Conn string `json:"conn"`           // chosen by the opener, like a request id
	Addr string `json:"addr,omitempty"` // host:port, dialled from the host
	Recv int64  `json:"recv"`           // bytes received so far
	From int64  `json:"from"`           // offset of the first byte about to be sent
}

// JoinParams names the port where the client waits to be called back.
type JoinParams struct {
	Port uint16 `json:"port"`
}

// Pair is the pairing request, and also its answer.
type Pair struct {
	Proof string `json:"proof"`
	Name  string `json:"name"`
	Reach
}

// Reach is what a host tells the clients it lets in about ways to reach it.
type Reach struct {
	At    string `json:"at,omitempty"`    // host:port on its own network
	Relay string `json:"relay,omitempty"` // access:// address of the relay it is connected to
}

type ListenParams struct {
	Listen string `json:"listen"` // names the listener across reconnects
	Addr   string `json:"addr"`
}

// Listening is the first event of tcp.listen. Incoming follows per connection.
type Listening struct {
	Addr string `json:"addr"`
}

type Incoming struct {
	Conn string `json:"conn"`
	From string `json:"from"`
}

// Port is a TCP port some program on the host listens on.
type Port struct {
	Port    int    `json:"port"`
	Addr    string `json:"addr"`
	PID     int    `json:"pid,omitempty"`
	Process string `json:"process,omitempty"`
}

type Control struct {
	Signal string `json:"signal,omitempty"`
	Resize *PTY   `json:"resize,omitempty"`
	Ack    uint64 `json:"ack,omitempty"` // job.live, where datagrams do not work
}

// Job states.
const (
	Running  = "running"
	Exited   = "exited"
	Signaled = "signaled"
	Unknown  = "unknown" // the server restarted and lost the exit status
)

type JobResult struct {
	Job        string   `json:"job"`
	State      string   `json:"state"`
	ExitCode   *int     `json:"exit_code,omitempty"`
	Signal     string   `json:"signal,omitempty"`
	Reason     string   `json:"reason,omitempty"` // timeout | killed | stdin_aborted | output_limit | server_restarted
	Argv       []string `json:"argv,omitempty"`
	StartedAt  int64    `json:"started_at"`
	DurationMs int64    `json:"duration_ms"`
	Replayed   bool     `json:"replayed,omitempty"` // this id had already run
	PTY        bool     `json:"pty,omitempty"`
	Screen     bool     `json:"screen,omitempty"`  // its screen can be joined with job.live
	Viewers    int      `json:"viewers,omitempty"` // terminals showing it now
	Title      string   `json:"title,omitempty"`
	Stdout     *Output  `json:"stdout,omitempty"`
	Stderr     *Output  `json:"stderr,omitempty"`
	Note       string   `json:"note,omitempty"` // from the client
}

// ReadResult precedes Length bytes of FData for job.read.
type ReadResult struct {
	Size   int64  `json:"size"`
	Offset int64  `json:"offset"`
	Length int64  `json:"length"`
	State  string `json:"state"`
}

// Output is a bounded view of a stream. When Omitted is set, Data holds the
// head, Tail the tail, and bytes [Omitted[0], Omitted[1]) remain on the server.
type Output struct {
	Size     int64     `json:"size"`
	Data     string    `json:"data"`
	Tail     string    `json:"tail,omitempty"`
	Omitted  *[2]int64 `json:"omitted,omitempty"`
	Encoding string    `json:"encoding,omitempty"` // "base64" when not UTF-8
}

// MakeOutput builds an Output. head begins at offset 0; tail ends at size.
func MakeOutput(size int64, head, tail []byte) *Output {
	if int64(len(head)) < size {
		head, tail = trimEndRune(head), trimStartRune(tail)
	}
	return pack(size, head, tail)
}

func pack(size int64, head, tail []byte) *Output {
	o := &Output{Size: size}
	if int64(len(head)) < size {
		o.Omitted = &[2]int64{int64(len(head)), size - int64(len(tail))}
	} else {
		tail = nil
	}
	if utf8.Valid(head) && utf8.Valid(tail) {
		o.Data, o.Tail = string(head), string(tail)
	} else {
		o.Encoding = "base64"
		o.Data = base64.StdEncoding.EncodeToString(head)
		o.Tail = base64.StdEncoding.EncodeToString(tail)
	}
	return o
}

// parts returns the bytes of Data and Tail.
func (o *Output) parts() (head, tail []byte) {
	if o.Encoding == "" {
		return []byte(o.Data), []byte(o.Tail)
	}
	head, _ = base64.StdEncoding.DecodeString(o.Data)
	tail, _ = base64.StdEncoding.DecodeString(o.Tail)
	return head, tail
}

// Clean drops escape codes and overwritten progress lines.
func (o *Output) Clean() {
	if o == nil {
		return
	}
	head, tail := o.parts()
	head, tail = Clean(head), Clean(tail)
	if o.Data, o.Tail = string(head), string(tail); o.Encoding != "" {
		o.Data, o.Tail = base64.StdEncoding.EncodeToString(head), base64.StdEncoding.EncodeToString(tail)
	}
}

// Lines returns o with only the first head and the last tail lines. Omitted
// then covers what was left out here as well.
func (o *Output) Lines(head, tail int) *Output {
	if o == nil {
		return nil
	}
	first, last := o.parts()
	if o.Omitted == nil {
		last = first // all of it is here
	}
	a, z := firstLines(first, head), lastLines(last, tail)
	if o.Omitted == nil && len(a)+len(z) >= len(first) {
		a, z = first, nil
	}
	return pack(o.Size, a, z) // the host cut between characters, and this cuts between lines
}

// Need returns how many bytes a host must send from each end for that many
// lines. Where o has too few lines to tell, that is MaxView.
func (o *Output) Need(head, tail int) (h, t int) {
	if o == nil {
		return 0, 0
	}
	first, last := o.parts()
	if o.Omitted == nil {
		return len(firstLines(first, head)), len(lastLines(first, tail))
	}
	if h = len(firstLines(first, head)); bytes.Count(first, []byte("\n")) < head {
		h = MaxView
	}
	if t = len(lastLines(last, tail)); tail > 0 && t == len(last) {
		t = MaxView
	} else if tail > 0 {
		t++ // the newline before, which shows that the first line is whole
	}
	return h, t
}

func firstLines(b []byte, n int) []byte {
	for i, c := range b {
		if n <= 0 {
			return b[:i]
		}
		if c == '\n' {
			n--
		}
	}
	return b
}

func lastLines(b []byte, n int) []byte {
	if n <= 0 {
		return nil
	}
	for i := len(b) - 2; i >= 0; i-- { // a newline at the very end starts no line
		if b[i] == '\n' {
			if n--; n == 0 {
				return b[i+1:]
			}
		}
	}
	return b
}

func trimEndRune(b []byte) []byte {
	for i := 1; i <= utf8.UTFMax && i <= len(b); i++ {
		c := b[len(b)-i]
		if utf8.RuneStart(c) {
			if !utf8.FullRune(b[len(b)-i:]) {
				return b[:len(b)-i]
			}
			break
		}
	}
	return b
}

func trimStartRune(b []byte) []byte {
	for i := 0; i < utf8.UTFMax-1 && i < len(b); i++ {
		if utf8.RuneStart(b[i]) {
			return b[i:]
		}
	}
	return b
}

type FSParams struct {
	Path     string `json:"path"`
	Offset   int64  `json:"offset,omitempty"`
	Limit    int64  `json:"limit,omitempty"`
	Snapshot string `json:"snapshot,omitempty"` // fs.read: "new" or the token from a previous page
	Size     int64  `json:"size,omitempty"`     // fs.write: declared body size
	SHA256   string `json:"sha256,omitempty"`   // fs.write: declared body hash, if known beforehand
	IfMatch  string `json:"if_match,omitempty"` // sha256 of the current file, or "absent"
	Mode     uint32 `json:"mode,omitempty"`
	MTime    int64  `json:"mtime,omitempty"` // fs.write: unix ms to give the file
	Mkdirs   bool   `json:"mkdirs,omitempty"`
	Old      string `json:"old,omitempty"` // fs.edit
	New      string `json:"new,omitempty"`
	All      bool   `json:"all,omitempty"`
}

type FSResult struct {
	Path     string  `json:"path"`
	Kind     string  `json:"kind,omitempty"` // file | dir | symlink | other
	Size     int64   `json:"size"`
	Mode     string  `json:"mode,omitempty"`
	MTime    int64   `json:"mtime,omitempty"`
	SHA256   string  `json:"sha256,omitempty"`
	Offset   int64   `json:"offset,omitempty"`
	Length   int64   `json:"length,omitempty"` // fs.read: bytes that follow
	EOF      bool    `json:"eof,omitempty"`
	Snapshot string  `json:"snapshot,omitempty"`
	Replaced int     `json:"replaced,omitempty"`
	Entries  []Entry `json:"entries,omitempty"`
	More     int     `json:"more,omitempty"` // fs.list: entries not returned
}

type Entry struct {
	Name  string `json:"name"`
	Kind  string `json:"kind"`
	Size  int64  `json:"size"`
	MTime int64  `json:"mtime"`
	Mode  uint32 `json:"mode,omitempty"` // permission bits
}

// Capacity describes a moment on a host. Optional measurements distinguish
// an unavailable reading from a real zero.
type Capacity struct {
	OS                 string   `json:"os"`
	Arch               string   `json:"arch"`
	CPUs               int      `json:"cpus"`
	RunningJobs        int      `json:"running_jobs"`
	MaxJobs            int      `json:"max_jobs"`
	Load1m             *float64 `json:"load_1m,omitempty"`
	MemoryAvailableMiB *int64   `json:"memory_available_mib,omitempty"`
	MemoryPressure     string   `json:"memory_pressure,omitempty"`
}

type Limits struct {
	MaxRunning     int   `json:"max_running"`
	JobRetentionMs int64 `json:"job_retention_ms"`
	SnapshotBytes  int64 `json:"snapshot_bytes"`
	SnapshotTTLMS  int64 `json:"snapshot_ttl_ms"`
}

type Info struct {
	Version   string   `json:"version"`
	Hostname  string   `json:"hostname"`
	OS        string   `json:"os"`
	Arch      string   `json:"arch"`
	User      string   `json:"user"`
	Home      string   `json:"home"`
	Shell     string   `json:"shell"`
	Time      int64    `json:"time"`
	Principal string   `json:"principal"`
	Caps      []Caps   `json:"caps"` // every entry must allow an action
	Features  []string `json:"features,omitempty"`
	Limits    *Limits  `json:"limits,omitempty"`
	Reach
}

// Caps is a permission set. The zero value permits nothing.
type Caps struct {
	Ops   []string   `json:"ops"`             // "*", "exec", "job.observe", "fs.read", "fs.write", "net"
	Exec  [][]string `json:"exec,omitempty"`  // argv prefixes; a final "$" means exact
	Paths []string   `json:"paths,omitempty"` // absolute roots for fs.* and cwd
	Net   []string   `json:"net,omitempty"`   // host:port tunnels may reach; "*" matches either part
}

// AllowsAddr compares the address as written. It does not resolve names, so a
// rule for "localhost" does not cover "127.0.0.1".
func (c Caps) AllowsAddr(addr string) bool {
	if len(c.Net) == 0 {
		return true
	}
	h, p, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	for _, r := range c.Net {
		if rh, rp, err := net.SplitHostPort(r); err == nil && (rh == "*" || strings.EqualFold(rh, h)) && (rp == "*" || rp == p) {
			return true
		}
	}
	return false
}

func (c Caps) AllowsOp(op string) bool {
	for _, o := range c.Ops {
		if o == "*" || o == op {
			return true
		}
	}
	return false
}

func (c Caps) AllowsArgv(argv []string) bool {
	if len(c.Exec) == 0 {
		return true
	}
rules:
	for _, r := range c.Exec {
		exact := len(r) > 0 && r[len(r)-1] == "$"
		if exact {
			r = r[:len(r)-1]
		}
		if len(r) == 0 || len(argv) < len(r) || (exact && len(argv) != len(r)) {
			continue
		}
		for i := range r {
			if r[i] != argv[i] {
				continue rules
			}
		}
		return true
	}
	return false
}

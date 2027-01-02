package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"

	xterm "golang.org/x/term"

	"github.com/Lab86-io/access/internal/client"
	"github.com/Lab86-io/access/internal/wire"
)

// agent is a coding agent that takes a prompt on its command line. The prompt
// goes right after these words, and anything the user adds goes after it: some
// options take every word that follows them.
type agent struct {
	name        string
	open, print []string
}

var agents = []agent{
	{"claude", []string{"claude"}, []string{"claude", "-p"}},
	{"codex", []string{"codex"}, []string{"codex", "exec"}},
	{"gemini", []string{"gemini", "-i"}, []string{"gemini", "-p"}},
	{"cursor-agent", []string{"cursor-agent"}, []string{"cursor-agent", "-p"}},
	{"opencode", []string{"opencode", "--prompt"}, []string{"opencode", "run"}},
}

func (a agent) argv(print bool, prompt string, more []string) []string {
	words := a.open
	if print {
		words = a.print
	}
	argv := slices.Clone(words)
	if prompt != "" {
		if prompt[0] == '-' {
			prompt = " " + prompt // or it would be read as an option
		}
		argv = append(argv, prompt)
	}
	return append(argv, more...)
}

// cmdAsk gives a prompt to a coding agent on another machine.
func cmdAsk(ctx context.Context, fs *flag.FlagSet, in []string) {
	const form = `access ask HOST "PROMPT" [-p] [--with claude|codex|gemini|cursor-agent|opencode] [--here] [--cwd DIR] [-- OPTIONS]`
	with := fs.String("with", os.Getenv("ACCESS_AGENT"), "")
	print := fs.Bool("p", false, "")
	fs.BoolVar(print, "print", false, "")
	here := fs.Bool("here", false, "")
	cwd := fs.String("cwd", "", "")
	a := parse(fs, in)
	if len(a.pos) == 0 {
		die(errors.New("usage: " + form))
	}
	host, prompt := a.pos[0], strings.Join(a.pos[1:], " ")
	var stdin []byte
	if piped() {
		var err error
		if stdin, err = io.ReadAll(os.Stdin); err != nil {
			die(err)
		}
		if prompt == "" {
			prompt, stdin = strings.TrimSpace(string(stdin)), nil
		}
	}
	if prompt == "" {
		die(errors.New("what should it do? " + form))
	}
	// Without a terminal there is nobody to answer questions.
	if stdin != nil || !xterm.IsTerminal(int(os.Stdin.Fd())) || !xterm.IsTerminal(int(os.Stdout.Fd())) {
		*print = true
	}
	use := agents
	if *with != "" {
		i := slices.IndexFunc(agents, func(x agent) bool { return x.name == *with || x.name == *with+"-agent" })
		if i < 0 {
			die(fmt.Errorf("access does not know how to start %q; usage: %s", *with, form))
		}
		use = agents[i : i+1]
	}
	hosts := strings.Split(host, ",")
	if *here {
		askHere(ctx, use, host, prompt, *print, stdin, a.rest)
	}
	if len(hosts) > 1 {
		if !*print {
			die(errors.New("several machines can only be asked with -p, which prints the answers"))
		}
		os.Exit(askAll(ctx, use, hosts, prompt, *cwd, stdin, a.rest))
	}
	if *print {
		code, err := askThere(ctx, use, host, prompt, *cwd, stdin, a.rest, os.Stdout, os.Stderr)
		if missing(err) {
			askHere(ctx, use, host, prompt, true, stdin, a.rest)
		} else if err != nil {
			die(err)
		}
		os.Exit(code)
	}
	var tries []wire.ExecParams
	for _, x := range use {
		tries = append(tries, wire.ExecParams{Argv: x.argv(false, prompt, a.rest), Cwd: *cwd})
	}
	err := openShell(ctx, host, "", tries)
	if !missing(err) {
		die(err)
	}
	askHere(ctx, use, host, prompt, false, nil, a.rest)
}

// piped reports whether standard input holds data and not a person.
func piped() bool {
	st, err := os.Stdin.Stat()
	return err == nil && (st.Mode()&os.ModeNamedPipe != 0 || st.Mode().IsRegular())
}

// missing reports whether a program is not installed on the host.
func missing(err error) bool {
	var we *wire.Error
	return errors.As(err, &we) && we.Code == "not_found" && we.Executed == wire.ExecNo
}

// askThere prints what the first of the agents that is installed answers.
func askThere(ctx context.Context, use []agent, host, prompt, cwd string, stdin []byte, more []string, out, errs io.Writer) (int, error) {
	c, err := dial(host)
	if err != nil {
		return 255, err
	}
	defer c.Close()
	for _, x := range use {
		ctl := make(chan wire.Control, 4)
		go forwardSignals(ctl)
		s := client.Streams{Stdout: out, Stderr: errs, Control: ctl}
		if stdin != nil {
			s.Stdin = bytes.NewReader(stdin)
		}
		var r *wire.JobResult
		if r, err = c.Run(ctx, wire.ExecParams{Argv: x.argv(true, prompt, more), Cwd: cwd}, s); missing(err) {
			continue
		} else if err != nil {
			return 255, err
		}
		return exitCode(r), nil
	}
	return 255, err
}

// askAll asks several machines at once and prints each answer when it is whole.
func askAll(ctx context.Context, use []agent, hosts []string, prompt, cwd string, stdin []byte, more []string) int {
	var mu sync.Mutex
	var wg sync.WaitGroup
	worst := 0
	for _, h := range hosts {
		wg.Go(func() {
			var out, errs bytes.Buffer
			code, err := askThere(ctx, use, h, prompt, cwd, stdin, more, &out, &errs)
			mu.Lock()
			defer mu.Unlock()
			worst = max(worst, code)
			fmt.Printf("== %s\n%s\n", h, strings.TrimSpace(out.String()))
			if err != nil {
				fmt.Fprintf(os.Stderr, "access: %s: %s\n", h, safe(asError(err).Message))
			} else if code != 0 {
				fmt.Fprintf(os.Stderr, "access: %s: exit code %d %s\n", h, code, safe(strings.TrimSpace(errs.String())))
			}
		})
	}
	wg.Wait()
	return worst
}

// askHere starts an agent on this machine that works on the host through access.
// It never returns.
func askHere(ctx context.Context, use []agent, host, prompt string, print bool, stdin []byte, more []string) {
	for _, x := range use {
		bin, err := exec.LookPath(x.open[0])
		if err != nil {
			continue
		}
		task := fmt.Sprintf("This task is about the remote machine %q, not the one you run on. "+
			"Work on it only through the access command line tool, for example: access exec %s -- uname -a. "+
			"Run \"access skill\" once to learn how. The task:\n\n%s", host, host, prompt)
		argv := x.argv(print, task, more)
		fmt.Fprintf(os.Stderr, "access: %s runs here and works on %s through access\n", x.name, host)
		cmd := exec.CommandContext(ctx, bin, argv[1:]...)
		cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
		if stdin != nil {
			cmd.Stdin = bytes.NewReader(stdin)
		}
		err = cmd.Run()
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			os.Exit(max(ee.ExitCode(), 1))
		} else if err != nil {
			die(err)
		}
		os.Exit(0)
	}
	var names []string
	for _, x := range use {
		names = append(names, x.name)
	}
	die(fmt.Errorf("no coding agent found on %s or here; access looked for %s", host, strings.Join(names, ", ")))
}

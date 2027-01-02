package main

import (
	"flag"
	"fmt"
	"os"
	"slices"
	"strings"
)

// commands are the words that main understands, in the order of the usage text.
var commands = strings.Fields(`find pair relay up shell attach ui show run exec ask capacity jobs wait share unshare observe kill output screen type cp read write
	edit ls stat forward ports proxy ssh-config id host info grant serve service address authorize revoke race mcp skill completion version help`)

// Scripts ask axs itself for the words, so they never go out of date.
var completions = map[string]string{
	"bash": `_axs() {
  COMPREPLY=()
  [ "$COMP_CWORD" -gt 2 ] && return
  COMPREPLY=($(compgen -W "$(axs completion words "$COMP_CWORD" "${COMP_WORDS[1]}" 2>/dev/null)" -- "${COMP_WORDS[COMP_CWORD]}"))
}
complete -o default -F _axs axs
`,
	"zsh": `#compdef axs
_axs() {
  if (( CURRENT > 3 )); then _files; return; fi
  local -a words_
  words_=(${(f)"$(axs completion words $((CURRENT - 1)) "${words[2]}" 2>/dev/null)"})
  if (( CURRENT == 3 )) && [[ $words[2] == cp ]]; then _files; words_=(${^words_}:); compadd -S '' -a words_; else compadd -a words_; fi
}
if [ "$funcstack[1]" = "_axs" ]; then _axs "$@"; else compdef _axs axs; fi
`,
	"fish": `complete -c axs -f -n 'test (count (commandline -opc)) -eq 1' -a '(axs completion words 1)'
complete -c axs -f -n 'test (count (commandline -opc)) -eq 2' -a '(axs completion words 2 (commandline -opc)[2])'
`,
	"powershell": `Register-ArgumentCompleter -Native -CommandName axs -ScriptBlock {
  param($word, $ast, $at)
  $n = $ast.CommandElements.Count - [int]($word -ne '')
  if ($n -le 2) { axs completion words $n "$($ast.CommandElements[1])" | Where-Object { $_ -like "$word*" } }
}
`,
}

func cmdCompletion(fs *flag.FlagSet, in []string) {
	a := parse(fs, in)
	if len(a.pos) > 1 && a.pos[0] == "words" {
		cmd := ""
		if len(a.pos) > 2 {
			cmd = a.pos[2]
		}
		for _, w := range words(a.pos[1], cmd) {
			fmt.Println(w)
		}
		return
	}
	if len(a.pos) != 1 || completions[a.pos[0]] == "" {
		die(fmt.Errorf("usage: axs completion bash|zsh|fish|powershell; add this to ~/.zshrc or ~/.bashrc: eval \"$(axs completion zsh)\" (or bash)"))
	}
	os.Stdout.WriteString(completions[a.pos[0]])
}

// words lists what may stand at a position: a command or host, then a host.
func words(at, cmd string) []string {
	hosts := hostNames()
	for _, m := range lastSeen() {
		if m.was == ready {
			hosts = append(hosts, m.Name)
		}
	}
	slices.Sort(hosts)
	hosts = slices.Compact(hosts)
	if at == "1" {
		return append(hosts, commands...)
	}
	switch cmd {
	case "shell", "attach", "run", "exec", "ask", "capacity", "jobs", "wait", "share", "unshare", "observe", "kill", "output", "screen", "type", "cp", "read", "write", "edit", "ls", "stat",
		"forward", "ports", "proxy", "ssh-config", "info", "grant", "race", "up":
		return hosts
	case "host":
		return []string{"add", "ls", "rm", "trust", "distrust"}
	case "relay":
		return []string{"on", "off", "serve"}
	case "service":
		return []string{"install", "uninstall", "status"}
	case "completion":
		return []string{"bash", "zsh", "fish", "powershell"}
	}
	return nil
}

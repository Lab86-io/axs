# axs

A remote shell for people and agents. It survives a lost connection, and one program is the client, the server and an MCP bridge.

```sh
npm install -g axs-shell
axs pair          # on the machine you want to reach, on any network; it shows a code
axs pair CODE     # on this one
```

Or without installing it, as an MCP server for a coding agent:

```sh
claude mcp add axs -- npx -y axs-shell mcp
```

npm starts axs through Node.js, which takes about 40 ms each time. Homebrew, apt and the [other ways to install it](https://github.com/Lab86-io/axs#install) do not.

axs is a prototype that nobody outside the project has audited. Read [the manual](https://github.com/Lab86-io/axs#readme) first.

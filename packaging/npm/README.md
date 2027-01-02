# Access

A remote shell for people and agents. It survives a lost connection, and one program is the client, the server and an MCP bridge.

```sh
npm install -g access-shell
access pair          # on the machine you want to reach; it shows a code
access pair CODE     # on this one
```

Or without installing it, as an MCP server for a coding agent:

```sh
claude mcp add access -- npx -y access-shell mcp
```

npm starts access through Node.js, which takes about 40 ms each time. Homebrew, apt and the [other ways to install it](https://github.com/Lab86-io/access#install) do not.

Access is a prototype that nobody outside the project has audited. Read [the manual](https://github.com/Lab86-io/access#readme) first.

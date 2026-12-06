package skills

// configureMCPSkillDir est le sous-répertoire de la skill fournie d'office
// qui guide l'utilisateur dans la déclaration d'un serveur MCP.
const configureMCPSkillDir = "configure-mcp"

const configureMCPSkillContent = `---
name: configure-mcp
description: Guides the user in declaring an MCP (Model Context Protocol) server in the bot's configuration. Use when they want to add, modify, disable or troubleshoot an MCP server, or give the bot new tools via MCP.
---
# Configuring an MCP server

MCP servers are declared in the ` + "`.bot_mcp.json`" + ` file at the root of the
workspace. Their tools appear at the next bot startup under the name
` + "`mcp_<server>_<tool>`" + `.

**Your file tools (create_file/edit_file/read_file) refuse this file**
(protected: it declares commands launched under the real identity). You write
it yourself with **run_shell with ` + "`as_real_user: true`" + `**: the user sees the exact
command and confirms it. No other workaround (no sandboxed run_shell, which
would fail or produce a file rejected at load time).

**Writing** (full workspace path is in your system prompt): whole file,
created with 0600 permissions and owned by the real user, e.g.:

` + "```" + `
umask 077 && cat > <workspace>/.bot_mcp.json <<'EOF'
{ ... complete JSON ... }
EOF
` + "```" + `

A single ` + "`as_real_user`" + ` call is enough (no ` + "`as_real_user_window`" + `). If the file
already exists, read it first (` + "`cat <workspace>/.bot_mcp.json`" + ` with as_real_user), merge
(add/modify the entry in ` + "`mcpServers`" + ` without overwriting the others), then rewrite
the whole file. Then check validity (` + "`python3 -m json.tool <file>`" + `,
as_real_user too). Never display the file's content again: it may contain
secrets (` + "`env`" + `/` + "`headers`" + `).

**NEVER write the configuration in another file** (no
` + "`.mcp_config.json`" + `, nor a "server" file with clientId/scopes...): the bot
only reads ` + "`.bot_mcp.json`" + ` and would silently ignore any other file.

**OAuth**: for a remote server that requires OAuth (Slack, Notion...), add
an ` + "`oauth`" + ` object to the server (never an Authorization header in addition). The
bot runs the flow itself (code + PKCE): at the next ` + "`./bot chat`" + `, it prints a URL
and opens the browser; tokens are stored (and refreshed) in
` + "`.bot_mcp_tokens.json`" + `. In mail mode, only tokens already obtained are used:
tell the user to authorize once in chat mode first.
- ` + "`\"oauth\": {}`" + ` is enough if the server advertises its metadata and accepts
  dynamic client registration.
- Otherwise, client pre-registered with the provider: ` + "`clientId`" + `, ` + "`clientSecret`" + `,
  ` + "`scopes`" + ` (list) and ` + "`callbackPort`" + ` (fixed local port; the redirect URL
  ` + "`http://localhost:<port>/callback`" + ` must be declared with the provider).
  If discovery fails: ` + "`authorizationUrl`" + ` + ` + "`tokenUrl`" + `.
Never put clientId/clientSecret/scopes in a file other than
` + "`.bot_mcp.json`" + `, under the server's ` + "`oauth`" + ` key.

## Steps

1. **Ask what they want to connect** (file access, GitHub, database,
   browser...) and whether they know the desired MCP server (its
   documentation almost always gives the launch command or the URL).
2. **Identify the transport**:
   - local server launched by a command (the most common, e.g. ` + "`npx`" + `,
     ` + "`uvx`" + `, a binary) → ` + "`command`" + ` and ` + "`args`" + ` fields;
   - remote HTTP server (Streamable HTTP) → ` + "`url`" + ` field.
   Exactly one of the two per server.
3. **Check prerequisites** with run_shell if needed, e.g. ` + "`which npx`" + ` or
   ` + "`which uvx`" + ` (the launcher must be installed and in the bot's PATH).
4. **Secrets**: tokens/API keys go in ` + "`env`" + ` (stdio) or ` + "`headers`" + ` (http).
   Do not ask for them in the conversation if the user can put them
   themselves; remind them never to share them elsewhere.
5. **Write the complete JSON** (whole file, not a fragment) as described
   above (run_shell as_real_user), merging with the existing content.
6. **Restart**: the bot loads the configuration only once, at startup.
   After a change, quit and relaunch ` + "`./bot chat`" + `.
   A ` + "`MCP \"name\": ...`" + ` warning is shown at launch if a server
   fails; the others keep working.
7. **Verify** after restart: the ` + "`mcp_<server>_*`" + ` tools must be
   available; offer to test one.

## Format

` + "```" + `json
{
  "mcpServers": {
    "files": {
      "command": "npx",
      "args": ["-y", "@modelcontextprotocol/server-filesystem", "/home/user/docs"]
    },
    "github": {
      "command": "npx",
      "args": ["-y", "@modelcontextprotocol/server-github"],
      "env": {"GITHUB_PERSONAL_ACCESS_TOKEN": "ghp_..."}
    },
    "remote": {
      "url": "https://example.org/mcp",
      "headers": {"Authorization": "Bearer ..."},
      "timeout": "2m"
    },
    "slack": {
      "url": "https://mcp.slack.com/mcp",
      "oauth": {"clientId": "...", "clientSecret": "...", "scopes": ["channels:history"], "callbackPort": 3118}
    },
    "old": {"command": "my-server", "disabled": true}
  }
}
` + "```" + `

Fields per server: ` + "`command`" + `, ` + "`args`" + `, ` + "`env`" + `, ` + "`cwd`" + ` (stdio); ` + "`url`" + `,
` + "`headers`" + `, ` + "`oauth`" + ` (http); ` + "`timeout`" + ` (max duration of a tool call, default 60s);
` + "`disabled`" + ` (true = declared but ignored). Server name: letters, digits,
` + "`_`" + ` and ` + "`-`" + `, 32 characters max. Any other field is rejected (the whole
file is then ignored, with a warning).

## Troubleshooting

- **No mcp_* tool after restart**: is the file really named
  ` + "`.bot_mcp.json`" + ` (leading dot) at the workspace root, valid JSON, and
  owned by the user (not a symlink)? Look at the warning message at launch.
- **"executable file not found"** when launching: ` + "`command`" + ` not found
  in the PATH; use an absolute path or install the launcher.
- **Server slow to start**: the connection is abandoned after 30s
  (first ` + "`npx -y`" + ` downloading the package); retry once the package is cached.
- **HTTP error 401/403**: check the token in ` + "`headers`" + `.
- **"OAuth authorization required"**: run ` + "`./bot chat`" + ` and authorize in the browser.
  To reauthorize from scratch, the user deletes the server's entry in
  ` + "`.bot_mcp_tokens.json`" + `.
`

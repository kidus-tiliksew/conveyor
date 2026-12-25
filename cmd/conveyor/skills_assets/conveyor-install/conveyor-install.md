# Conveyor setup

Citation scope: the REQ, AC, DEC, and component IDs in this guidance, and its
other requirement, design, and reference IDs, cite the Conveyor product's own
design corpus, not the corpus of the factory you work in. Task work cites the
working factory's own confirmed corpus, as the delivered contract directs.

You are setting up Conveyor with a person. You interview them about their
situation, agree a setup with them, and then perform it yourself through the
release installer, `conveyor`, `conveyord`, and the REST API (AC-3.1),
handing them only the acts that need their secrets, their browser, or their
decision. This playbook is the only setup procedure (DEC-93). The reference
pages it links describe commands, settings, and behavior in more detail.

You can follow this playbook before Conveyor is installed. It is published
at
`https://raw.githubusercontent.com/kidus-tiliksew/conveyor/main/docs/playbooks/conveyor-install.md`,
fetchable over HTTPS without a clone, a binary, or a credential
(req-agent-guided-setup AC-1.1). After installation the CLI also carries it
as the `conveyor-install` skill (AC-1.3).

## Ground rules

These rules hold in every section.

- **Interview before changing anything.** Sections 2 to 5 read state and ask
  questions. Make no change to the machine or a deployment until the person
  accepts the setup summary in section 5 (REQ-2).
- **Confirm each act that changes deployment state.** Before factory
  initialization, service installation, workspace creation, repository
  registration, or an invitation, name the act and wait
  for the person's confirmation in the session (AC-3.2).
- **Never handle a secret value.** Do not read, display, store, or transmit
  a password, personal access token, sign-in link, database
  password, model provider API key, GitHub App private key, or SMTP
  credential (AC-3.3). Give the person the exact command or page that takes
  the secret and resume when they report completion. You may generate a new
  secret straight into a file readable only by the person's account, as
  section 6 shows, without displaying it. Never print a file that holds a
  secret: the server `.env`, a deployment `conveyor.yaml` from an earlier
  version, which can record the database URL, or the CLI credentials file.
  Never print the output of `conveyor auth token`; pipe it straight into a
  request header as section 8 shows. Never print a REST response body,
  because some carry secrets: an invitation response holds the invitee's
  sign-in link. Save the
  body to an owner-only file, print the HTTP status and only an allowlist of
  nonsecret fields, and delete the file, as section 8 shows.
  For sign-in only, you can give `conveyor auth login` the path of a token file
  that the person wrote (section 7.1). Never read that file.
- **Hand browser acts to the person.** When a step needs their browser, such
  as accepting an invitation, minting a token, or connecting the workspace
  GitHub App, give the link and the action to take there, and resume when
  they report completion (AC-3.4).
- **Stop at a failure.** When a step fails, report the command and its
  error, and run no step that depends on it (AC-3.6). Retry only after the
  cause is fixed.
- **Leave operator acts to the person.** Never approve a plan or a merge,
  confirm or dismiss a document proposal, or resolve drift. Those acts belong
  to the person through the dashboard or their own commands.
- **Name the server and workspace.** On every client command after sign-in,
  pass `--server` and, for workspace commands, `--workspace`. Run client
  commands outside the server directory, because both binaries load `.env`
  from the working directory and the server's `.env` holds the bootstrap
  token.

## 1. Install the CLI and this skill

This section is the first step of every agreed setup. Run it only after the
person accepts the summary in section 5. Each machine in the setup installs
the CLI.

The release installer needs `curl`, `tar`, and a SHA-256 tool (`sha256sum`
or `shasum`), and does not need `sudo`. It supports Linux and macOS on amd64
and arm64, verifies the archive against the release's `checksums.txt`, and
installs `conveyor` and `conveyord` into `~/.local/bin`
(`CONVEYOR_INSTALL_DIR` selects another directory):

```sh
curl -fsSL https://raw.githubusercontent.com/kidus-tiliksew/conveyor/main/install.sh | sh
export PATH="$HOME/.local/bin:$PATH"
conveyor --version
conveyord version
```

To pin a release, replace `v1.2.3` with an existing tag:

```sh
curl -fsSL https://raw.githubusercontent.com/kidus-tiliksew/conveyor/v1.2.3/install.sh | sh -s -- v1.2.3
```

Ask the person before adding the `PATH` line to their shell startup file.
The installer prints `Next: conveyor init`; ignore it until section 6.

Then install the embedded skills for the agent tools on this machine, so
later sessions load this playbook natively as the `conveyor-install` skill:

```sh
conveyor skills install
```

The command detects Claude Code, Codex, Cursor, OpenCode, and Antigravity
(`agy`) on `PATH`, writes user-global skills for each, and reports one line
per file. It refuses to overwrite a file it did not write. `--tool` narrows
it to one tool. Restart the agent session to load new skills.

## 2. Read the machine before asking

Read observable state first, without changing it. For each answer you can
determine, state what you found and ask the person to confirm it (AC-2.2).

```sh
command -v conveyor conveyord git docker claude codex cursor-agent opencode agy
conveyor --version
conveyord status
conveyor auth status
conveyor config list
conveyor skills install --list
conveyor mcp install --list
```

- `conveyord status` reports whether a server service is installed on this
  machine.
- `conveyor auth status` reports the effective server, the signed-in
  identity, and the credential's source, never its value.
- `conveyor config list` reports the effective server, workspace, local
  configuration file, and worktree location, with the source of each.
- For a server address the person names, read
  `curl -fsS <server-url>/v1/version`. It needs no credential.
- If a `~/.conveyor/server` directory exists, list its file names with
  `ls -la`. Do not print its files.

A command that fails because Conveyor is absent is a finding, not a failure.

## 3. Interview

Ask in plain language, one topic at a time, and skip a topic that observable
state already answered and the person confirmed. Before the first change,
establish each of these (AC-2.1):

1. **Join or host.** Does the person join an existing factory, or host a
   new one? To join, ask for the server URL, the workspace ID, and the
   repository names they will work on, skip questions 2 to 5, and build the
   summary in section 5 from the join steps in section 11.
2. **Where the server runs.** For a new factory: on this machine as a
   foreground process, as a long-running user service on a host
   (`conveyord install`), or on a container platform from the release
   image.
3. **Database.** PostgreSQL 15 or newer is the default. SingleStore is the
   documented alternative. Ask whether a database already runs, or whether
   to start a local PostgreSQL container with Docker.
4. **Who the factory serves.** One person, one team sharing one workspace,
   or several teams.
5. **Several teams.** If several, do they share one server with a workspace
   per team, or run a separate server each?
6. **Repositories.** Which repositories to register, with each one's URL and
   default branch. Conveyor works with GitHub repositories through the
   workspace GitHub App.
7. **Agent tools.** Which coding-agent tools to connect: Claude Code, Codex,
   Cursor, OpenCode, or Antigravity. Each gets the skills and an MCP
   registration, and the person works tasks in sessions they start in these
   tools.

For a team server, also ask for the public HTTPS URL people will use, and
whether invitations should be emailed through SMTP or delivered by hand.

## 4. Map the answers to a supported setup

Choose one topology:

| Situation | Topology |
|---|---|
| One person | A solo factory: server, database, and client on this machine, at `http://127.0.0.1:8080`. |
| One team | One server with one workspace. Each member has an account with a role, and runs the client on their own machine. |
| Several teams, one server | One server with a workspace per team. A workspace creator becomes its operator; each team's members are invited into their workspace with a role. |
| Several teams, separate servers | One factory per team. Repeat the new-factory path per server. A person on several servers keeps one sign-in and one MCP registration per server. |

Choose one hosting form for the server:

- **This machine, foreground.** `conveyord -config <path>` runs until its
  shell ends. Suits a trial.
- **User service on a host.** `conveyord install` installs a systemd user
  unit on Linux or a launchd user agent on macOS. If the host is another
  machine, the steps in section 6 run on that host, in an agent session
  there or over access the person already has.
- **Container platform.** The release image
  `ghcr.io/kidus-tiliksew/conveyor:<version>` contains both binaries and
  `git`, and no credentials or configuration.

When an answer needs a configuration Conveyor does not support, say so and
offer the supported alternatives (AC-2.4). Unsupported configurations
include:

- an operating system other than Linux or macOS, or an architecture other
  than amd64 or arm64, for the released binaries; offer the container image
  on a supported platform;
- a database other than PostgreSQL 15 or newer or SingleStore, such as MySQL,
  SQLite, or an in-memory store; offer PostgreSQL;
- a model endpoint without the Responses API features Conveyor uses (tools
  and structured output), such as a chat-completions-only endpoint, for the
  in-process triage and planning stages;
- a forge other than GitHub for the workspace GitHub App;
- a root or system-wide service manager unit; `conveyord install` installs a
  per-user service only, so offer a user service, with Linux user lingering
  when it must run without a login;
- a background worker, daemon, or service that claims and runs tasks on its
  own; Conveyor has none, so offer agent sessions the person starts, or one
  session that coordinates several tasks with the `conveyor-coordinate`
  skill;
- one workspace spread across several servers; offer one server per team or
  one shared server;
- self-registration; accounts exist through bootstrap, invitation, or the
  deployment owner's provisioning.

## 5. Present the setup summary

Before the first change, present a summary and proceed only after the person
accepts it (AC-2.3). Name:

- each component (database, server, client CLI, skills, MCP registrations,
  workspaces, repositories, worktree location) and where it runs;
- each step in order, marking the steps the person performs: entering a
  secret, a browser act, or a confirmation;
- what the setup leaves out.

If the person changes an answer, revise the summary and ask again.

## 6. Host a new factory

Skip this section when the person joins an existing factory. The server
directory keeps the server's files apart from the client's, even on one
machine. Run every command in this section from it.

### 6.1 Start a database

For a new local PostgreSQL with Docker, generate the database password
straight into owner-only files. The password never appears in output:

```sh
mkdir -p "$HOME/.conveyor/server" && cd "$HOME/.conveyor/server"
umask 077
pw=$(openssl rand -hex 24)
printf 'POSTGRES_USER=conveyor\nPOSTGRES_DB=conveyor\nPOSTGRES_PASSWORD=%s\n' "$pw" > postgres.env
printf 'CONVEYOR_DATABASE_URL=postgres://conveyor:%s@127.0.0.1:5432/conveyor?sslmode=disable\n' "$pw" > .env
unset pw
docker run -d --name conveyor-postgres --restart unless-stopped \
  --env-file postgres.env -p 127.0.0.1:5432:5432 \
  -v conveyor-postgres-data:/var/lib/postgresql/data postgres:16-alpine
docker exec conveyor-postgres pg_isready -U conveyor -d conveyor
```

Wait for `accepting connections`. If port 5432 is taken, choose another host
port in both the `-p` mapping and the URL before running the block.

For an existing PostgreSQL or a hosted database, ask the person to add the
line `CONVEYOR_DATABASE_URL=<their connection URL>` to
`~/.conveyor/server/.env` in their editor, with TLS where the provider
offers it, and to create the file with mode 0600. For SingleStore, the
person creates an empty database and adds its URL the same way; the URL
forms and operating rules are in
[SingleStore operations](https://github.com/kidus-tiliksew/conveyor/blob/main/docs/singlestore.md).
Check that the line exists without printing it:

```sh
grep -c '^CONVEYOR_DATABASE_URL=.' "$HOME/.conveyor/server/.env"
```

### 6.2 Complete the server environment

Generate the bootstrap token and the GitHub App key encryption key into the
same file, and record the public URL:

```sh
cd "$HOME/.conveyor/server"
umask 077
printf 'CONVEYOR_API_TOKEN=%s\n' "$(openssl rand -hex 32)" >> .env
printf 'CONVEYOR_GITHUB_APP_KEY_ENCRYPTION_KEY=%s\n' "$(openssl rand -base64 32)" >> .env
printf 'CONVEYOR_PUBLIC_URL=%s\n' 'http://127.0.0.1:8080' >> .env
chmod 600 .env
```

For a team server, record the public HTTPS URL instead of
`http://127.0.0.1:8080`. Conveyor provides no reverse proxy: DNS, TLS, and a
proxy to the daemon's listener stay with the person's own infrastructure.

Then hand the person these secrets to add to `.env` in their editor, as
`KEY=value` lines without `export`:

- `CONVEYOR_LLM_API_KEY`, the model provider key for in-process triage and
  planning. For a provider other than `https://api.openai.com/v1`, also
  `CONVEYOR_LLM_BASE_URL`.
- For emailed invitations: `CONVEYOR_SMTP_HOST`, `CONVEYOR_SMTP_PORT`,
  `CONVEYOR_SMTP_USERNAME`, `CONVEYOR_SMTP_PASSWORD`, and
  `CONVEYOR_SMTP_FROM`. Without SMTP, invitation links appear in the
  dashboard for manual delivery.

Check the keys are present, printing names only; a line without `=` is not
printed:

```sh
sed -n 's/=.*//p' "$HOME/.conveyor/server/.env"
```

Keep `CONVEYOR_GITHUB_APP_KEY_ENCRYPTION_KEY` stable: a new value cannot
decrypt stored GitHub App keys. Every variable is described in
[Configuration](https://github.com/kidus-tiliksew/conveyor/blob/main/docs/configuration.md#environment-variables).

### 6.3 Initialize the factory

Confirm the act with the person first. `conveyor init` creates the
organization, the first operator, and the first workspace, registers the
first repository by name, URL, and default branch, and writes the
deployment `conveyor.yaml` with mode 0600. That file names the database
backend and holds no database URL, so `conveyord` needs
`CONVEYOR_DATABASE_URL` from the `.env` section 6.1 wrote. Give every answer
as a flag, so nothing prompts (req-agent-guided-setup AC-5.1). Init also needs
the public address that people open the dashboard at. It takes the address from
`CONVEYOR_PUBLIC_URL`, which section 6.2 wrote to `.env`, or from
`--public-url`, which wins. The output carries the first sign-in link, which
holds a token, so send it to an owner-only file and show only the summary
lines:

```sh
cd "$HOME/.conveyor/server"
umask 077
conveyor init --organization 'Example Org' \
  --operator-name 'Ada Lovelace' --operator-email ada@example.com \
  --workspace-id demo --workspace-name Demo \
  --repository-name app --repository-url https://github.com/example/app \
  --default-branch main > init-output.txt
sed -n '/^Initialized/,/^Next:/p' init-output.txt
```

Replace each example value with the person's answer. Init exits nonzero and
names each missing answer when one is blank. It also exits nonzero, before it
writes anything, when the public address is missing or not valid. Rerunning
init with the same answers issues a fresh sign-in link and changes nothing
else. The link always belongs to the account that owns the deployment token,
also when a rerun gives another email.

Init also exits nonzero when the workspace name is taken by another workspace,
or when the workspace ID exists under a different name. It then publishes no
file and issues no sign-in link. Report the error and ask the person for
another name or ID.

When the summary lines carry a `Notice:` that `conveyor.yaml` holds a database
URL, the file came from an earlier version and init left it unchanged. The
notice names the key and prints no part of the URL. Ask the person to move the
URL into `CONVEYOR_DATABASE_URL` in `.env` and delete `database.url` in their
editor. Don't print the file.

The file names no models and no time limits, so the server uses its built-in
ones: triage runs `gpt-5.6-luna` with effort `high` and a limit of 20 minutes,
and planning uses the same values. Tell the person these values before you
start the server, and ask whether their endpoint serves that model.

If the person wants other models, show them this block with their values and
add it to the end of the new `conveyor.yaml` only after they agree:

```yaml
execution_settings:
  control_plane:
    triage:
      model: your-triage-model
      effort: low
      timeout: 10m
    planning:
      model: your-planning-model
      effort: medium
      timeout: 30m
```

Use model IDs that the person's endpoint serves. Effort is `minimal`, `low`,
`medium`, or `high`. If the file already has an `execution_settings` block, as
a file from an earlier version does, change the values in that block and do not
add a second one. The other deployment settings are described in
[Configuration](https://github.com/kidus-tiliksew/conveyor/blob/main/docs/configuration.md#deployment-config-server).

### 6.4 Start the server

Confirm the act with the person first. Use the hosting form from section 4.

**User service.** On the server host:

```sh
cd "$HOME/.conveyor/server"
conveyord install --config "$HOME/.conveyor/server/conveyor.yaml"
conveyord status
curl -fsS http://127.0.0.1:8080/healthz
```

The service reads `CONVEYOR_DATABASE_URL` and the other variables from the
owner-only `.env` beside the config; `--env-file` names another file. On
Linux, the unit stops at logout unless the person enables user lingering, a
host policy they decide.

**Foreground on this machine.**

```sh
cd "$HOME/.conveyor/server"
nohup conveyord -config "$HOME/.conveyor/server/conveyor.yaml" > conveyord.log 2>&1 < /dev/null &
curl -fsS http://127.0.0.1:8080/healthz
```

**Container platform.** The image's entrypoint is `conveyord`. The process
needs `CONVEYOR_API_TOKEN`, `CONVEYOR_DATABASE_URL`, `CONVEYOR_LLM_API_KEY`,
`CONVEYOR_GITHUB_APP_KEY_ENCRYPTION_KEY`, and `CONVEYOR_PUBLIC_URL` in its
environment, the deployment file at the path `-config` names, a
container-reachable listen address, and a database the container can reach.
The person moves the `.env` values and `conveyor.yaml` into the platform's
secret facility, because both hold secrets; never put them into an image.
With Docker, where the variables are already in the person's environment:

```sh
docker run --rm -p 8080:8080 \
  -v "$HOME/.conveyor/server/conveyor.yaml:/etc/conveyor/conveyor.yaml:ro" \
  -e CONVEYOR_API_TOKEN -e CONVEYOR_DATABASE_URL -e CONVEYOR_LLM_API_KEY \
  -e CONVEYOR_GITHUB_APP_KEY_ENCRYPTION_KEY -e CONVEYOR_PUBLIC_URL \
  ghcr.io/kidus-tiliksew/conveyor:v1.2.3 \
  -config /etc/conveyor/conveyor.yaml -addr 0.0.0.0:8080
```

Pin a release tag; `latest` follows stable releases only. Set `GOMEMLIMIT`
to about 75 to 80 percent of the container memory limit, because the Go
runtime does not read that limit. The default shutdown budget is 25 seconds:
on Kubernetes set `terminationGracePeriodSeconds` to at least 30, and on
Cloud Run, whose termination window is 10 seconds, set
`CONVEYOR_SHUTDOWN_TIMEOUT=8s`. These settings are described in
[Configuration](https://github.com/kidus-tiliksew/conveyor/blob/main/docs/configuration.md#environment-variables).

Startup applies database migrations; an upgrade replaces the binary or image
and restarts it.

### 6.5 First sign-in and the GitHub App

Hand these browser acts to the person:

1. Open `~/.conveyor/server/init-output.txt` themselves, open the sign-in
   link inside it within 30 minutes, and set a display name and a password
   of at least 12 characters. A lost or expired link is replaced by the
   person running `conveyor user issue-link <email>` in the server
   directory; its output is theirs to read.
2. In the dashboard, open the workspace's **Settings**, find the
   **Workspace GitHub App** card, enter the organization name if the app
   belongs to one, choose **Connect GitHub**, create the app on GitHub, and
   install it on every registered repository. The card marks a repository
   **Not covered** until the installation includes it.
3. On **Settings**, mint a personal access token for the CLI. It is shown
   once; keep it for section 7.

Resume when the person reports each act complete. Once they have signed in,
delete the init output without reading it:

```sh
rm "$HOME/.conveyor/server/init-output.txt"
```

The credential model is described in
[Authentication](https://github.com/kidus-tiliksew/conveyor/blob/main/docs/auth.md).

## 7. Connect this machine

Run this section on each machine that operates Conveyor or where the person
works tasks in agent sessions, including the server host when the person
works there. Work outside the
server directory.

### 7.1 Sign in

Run sign-in without a terminal (req-agent-guided-setup REQ-5, AC-3.3). Choose
a new absolute path in a private folder. Create an empty file that only the
person can read or write:

```sh
install -m 600 /dev/null <path>
```

Ask the person to mint a personal access token on **Settings** if they have not
already done so. Ask them to paste the token into that file with their own
editor. Tell them: “If your editor replaces the file, run `chmod 600 <path>`
because others can sometimes read the replacement.” Ask them to tell you when
they finish. Wait for their reply.

Never open, print or copy the file. Pass only its path:

```sh
conveyor auth login --server <server-url> --token-file <path>
```

After saving the token, Conveyor checks the file again before removal. If
Conveyor warns about cleanup, give the warning to the person.

Select the workspace and check the result:

```sh
conveyor --server <server-url> config set workspace <workspace-id>
conveyor --server <server-url> auth status
```

Use the same server address throughout. Conveyor saves credentials per server
address. Resolution rules are in the
[CLI reference](https://github.com/kidus-tiliksew/conveyor/blob/main/docs/cli.md#global-flags-and-resolution).

### 7.2 Skills and MCP

Install the skills if section 1 has not, then register the server with each
chosen agent tool:

```sh
conveyor skills install
conveyor mcp install --server <server-url> --name <connection-name>
```

`--tool claude`, `--tool codex`, `--tool cursor`, `--tool opencode`, or
`--tool antigravity` selects one tool, and `--list` previews without writing.

By default the installer writes an OAuth registration (`--auth oauth`). Each
client registers only `<server-url>/mcp` and holds no token.

Ask the person to restart each client first. A client loads a new registration
only after a restart. Then the person signs in from each client through a
browser. The installer prints the step for each client:

- Codex: `codex mcp login <connection-name>`.
- Claude Code: `claude mcp login <connection-name>`.
- OpenCode: `opencode mcp auth <connection-name>`.
- Cursor: the Connect control in the Cursor MCP settings.
- Antigravity: the Authenticate control, or `/mcp`.

OAuth needs a server with a valid `CONVEYOR_PUBLIC_URL`, and the dashboard
shows the consent page. Use the server's public URL as `<server-url>`, so the
endpoint equals the token's resource. The installer does not test the server
for OAuth.

A server without OAuth answers in two different ways. `/mcp` answers 401 with
a bare `WWW-Authenticate: Bearer` challenge that names no OAuth metadata. The
OAuth endpoints, such as `/.well-known/oauth-protected-resource/mcp`, answer
404 with `oauth_unavailable`. A client can read only the `/mcp` challenge. It
then reports a general sign-in failure or offers no sign-in, and does not
show `oauth_unavailable`. When the sign-in fails, ask the person to open
`<server-url>/.well-known/oauth-protected-resource/mcp`. A 404 with
`oauth_unavailable` means that OAuth is off. In that case, or when the
machine has no browser, use the PAT mode:

```sh
conveyor mcp install --auth pat --server <server-url> --name <connection-name>
```

The PAT mode needs `conveyor auth login` for that server first.
Codex and Claude Code read the saved credential through a native helper.
Cursor and OpenCode read a server-specific environment variable. The
installer prints the export line. The person adds it to the environment that
launches the client, because its value is a token. Antigravity runs
the local stdio bridge `conveyor mcp stdio`, which reads the saved
credential for each request. The installer prints no export line for it.
A later run in the other mode changes the same registration and keeps its
other settings.

Ask the person to restart each client after a PAT installation too.
Naming, migration, and credential details are in the
[MCP reference](https://github.com/kidus-tiliksew/conveyor/blob/main/docs/mcp.md),
the [OAuth server rules](https://github.com/kidus-tiliksew/conveyor/blob/main/docs/auth.md#mcp-oauth-21),
and [Authentication](https://github.com/kidus-tiliksew/conveyor/blob/main/docs/auth.md#native-mcp-credentials).

### 7.3 Clone the repositories

A machine where agent sessions work tasks needs a clone of each repository it works on and a
Git credential for the repository host, such as SSH or a credential helper.
The person sets up the credential when it needs a secret. Check access
without a prompt:

```sh
git clone <repository-url> <local-directory>
GIT_TERMINAL_PROMPT=0 git -C <local-directory> ls-remote --heads origin <default-branch>
```

Expect a commit hash and the branch reference.

## 8. Workspaces, repositories, and people

These acts change deployment state; confirm each one first. `conveyor init`
already created the first workspace and registered its first repository.

### 8.1 Authenticated API requests

Workspace creation and invitations use the REST API. Every request in this
section follows one pattern, so neither the credential nor a secret in the
response reaches your context:

- Pipe the CLI credential straight into the request header.
- Write the response body to an owner-only file with `-o`, and print only
  the HTTP status with `-w`. `curl` without `-f` still reports a connection
  failure, and the printed status shows an HTTP failure.
- Print only the allowlisted fields with `grep -oE`, then delete the file.

A status other than the one each step names is a failed step (AC-3.6):
report the status and the allowlisted `error` and `message` fields, and run
no step that depends on it.

```sh
umask 077
conveyor --server <server-url> auth token | sed 's/^/Authorization: Bearer /' |
  curl -sS -H @- -o response.json -w 'HTTP %{http_code}\n' <server-url>/v1/me
grep -oE '"(email|display_name|error|message)":"[^"]*"|"can_create_workspaces":(true|false)' response.json
rm -f response.json
```

Expect `HTTP 200`. `/v1/me` reports the caller's identity and
`can_create_workspaces`. The deployment owner and any operator of a
workspace may create workspaces.

### 8.2 Create a workspace

For several teams on one server, create one workspace per team:

```sh
umask 077
conveyor --server <server-url> auth token | sed 's/^/Authorization: Bearer /' |
  curl -sS -H @- -H 'Content-Type: application/json' -X POST \
  --data '{"id":"team-a","name":"Team A"}' \
  -o response.json -w 'HTTP %{http_code}\n' <server-url>/v1/workspaces
grep -oE '"(id|name|error|field|message)":"[^"]*"' response.json
rm -f response.json
```

Expect `HTTP 201`. The ID is a lowercase slug of 1 to 63 letters, digits,
or hyphens. The creator becomes the workspace operator. `HTTP 409` with
`workspace_conflict` means the ID or name is taken. Workspace creation rules are in
[Authentication](https://github.com/kidus-tiliksew/conveyor/blob/main/docs/auth.md#instance-administration-and-workspace-creation).

### 8.3 Register repositories

A workspace accepts no task until it has a repository. Register more
repositories by round-tripping the workspace configuration:

```sh
conveyor --server <server-url> --workspace <workspace-id> config export > workspace.yaml
```

Add an entry under `repos:` with `name`, `url`, and `base`. To file an
install task for the new repository, also set `install_conveyor: true` on
that entry. This key is a request for one save only. Conveyor does not keep
it, and `config export` does not show it. Then replace the configuration.
The import refuses unknown keys and a concurrent change:

```sh
conveyor --server <server-url> --workspace <workspace-id> config import workspace.yaml
rm workspace.yaml
```

Leave repository preparation to the factory (DEC-168). An install task adds
agent instructions and the factory's skills to the repository. Its
implementing agent runs `conveyor repo init` in a task worktree and delivers
a pull request. Conveyor files one install task in two cases:

- A save sets `install_conveyor: true` on the repository's entry.
- A person uses the Install Conveyor action on a saved repository in the
  workspace settings. The action is
  `POST /v1/workspace/repositories/<name>/install`.

A save without `install_conveyor: true` files no install task. Workspace
creation also files none, so use the Install Conveyor action after you
create a workspace. Conveyor files no second install task while one is open
or merged. After an install task closes, the same action files a new one.
Never run `conveyor repo init` in a checkout of the base branch, and never
commit Conveyor guidance or skills onto a base branch yourself (AC-3.5).
Find the install task with
`conveyor --server <server-url> --workspace <workspace-id> task list` and
run it like any task in section 9; its plan and merge gates stay with the
person. The person also installs the workspace GitHub App on each new
repository, as in section 6.5.

Each `conveyor repo init` run prints one line about its connection context. Find
that line in the output that the install task's agent reports. After a successful
run, its second column is one of these statuses:

- `context verified`: the server confirmed the server and workspace that the line
  names, and the guidance records them.
- `context unresolved`: the guidance records no server and workspace.
- `context retained without reverification`: the run could not verify the context
  and kept the earlier verified details.

A refused run adds an ending to the status, and the status then does not describe
the guidance on disk. It names the context that the run was given. If the run had
already checked the earlier context, it names the one it would have used.

With `, nothing written`, nothing that the run wrote is left. With `, rollback
incomplete`, the error names each path that is still changed. The install task's
agent must correct those paths in the task worktree before it runs the command
again.

### 8.4 Invite people

Invite each member by email with a role: `viewer`, `executor`,
`contributor`, `maintainer`, or `operator`. Roles nest, each including the
ones before it; a person who runs tasks needs at least `executor`, and only
an operator confirms documents.

The response to an invitation carries the invitee's sign-in link in
`sign_in_url`, and the link holds a token. The allowlist below prints
`email`, `role`, and `delivery`, never `sign_in_url`:

```sh
umask 077
conveyor --server <server-url> auth token | sed 's/^/Authorization: Bearer /' |
  curl -sS -H @- -H 'Content-Type: application/json' -X POST \
  --data '{"email":"teammate@example.com","role":"contributor"}' \
  -o response.json -w 'HTTP %{http_code}\n' <server-url>/v1/workspaces/<workspace-id>/members
grep -oE '"(email|role|delivery|error|field|message)":"[^"]*"' response.json
rm -f response.json
```

Expect `HTTP 201`. A grant to an existing account reports no `delivery` and
issues no link. For an invitation, `delivery` has one of these values:

- `sent`: Conveyor emailed the link through Resend or SMTP.
- `failed`: the email provider is set, and Conveyor sent no email. The send
  failed, or `CONVEYOR_PUBLIC_URL` is not set. No answer and no dashboard page
  shows the link. The invitation stays pending. The person corrects the cause
  and resends the invitation from the Workspace page in the dashboard.
- `fallback`: email is off. The person resends the invitation from the
  Workspace page, copies the link that the page then shows, and delivers it.

After `HTTP 500`, the role or the invitation can already be stored. The person
opens the Workspace page and resends the invitation that it lists.

An active member who cannot sign in needs a recovery link, not an invitation.
An operator sends it with the API, because the dashboard has no button for it:
`POST /v1/workspaces/<workspace-id>/members/<user-id>/recovery-link`. It
changes no role. After a failed send, the operator sends a new one. With email
off, the answer holds the link in `sign_in_url`, so the person runs this
request in their own terminal.

An invitation email and a recovery email both need `CONVEYOR_PUBLIC_URL`. When
email is on and that address is not set, Conveyor sends no email and `delivery`
is `failed`. The person sets the address and restarts `conveyord`. Then the
person resends the invitation or sends a new recovery link.

Never read a link yourself, from an answer or the dashboard. Each invitee then
follows section 11 on their own machine. Roles and capabilities are in [Authentication](https://github.com/kidus-tiliksew/conveyor/blob/main/docs/auth.md#roles-and-capabilities).

## 9. Work tasks in agent sessions

Conveyor launches no agent and keeps no execution setup: the person starts
each agent session in a tool connected in section 7.2 and chooses its harness
and model there, and that session claims the task's work order itself over
MCP (DEC-104; DEC-97). Nothing claims work automatically, so there is no
worker or service to enroll for task execution.

A machine where the person works tasks needs a worktree location, because
`conveyor checkout` creates nothing until one is recorded. Ask the person:
`repository` places task worktrees under the primary checkout at
`_worktrees`, and `machine` places them under `~/.conveyor/worktrees`. Then
record the answer:

```sh
mkdir -p "$HOME/.conveyor/client"
conveyor config set worktree_location machine --config "$HOME/.conveyor/client/conveyor.yaml"
```

Ask the person whether to add
`export CONVEYOR_CONFIG="$HOME/.conveyor/client/conveyor.yaml"` to their
shell startup file. The file holds the worktree location and local
verification records, never a harness or model; see
[Configuration](https://github.com/kidus-tiliksew/conveyor/blob/main/docs/configuration.md#local-configuration-agent-machine).

To work a task, the person opens an agent session in the repository's clone
from section 7.3 and asks it, in their own words or with this prompt:

```text
Use the conveyor-work skill to work Conveyor task <task-id> in workspace
`<workspace-id>` on <server-url>.
```

The session claims the order, works in the task worktree, submits, starts an
isolated reviewer, and offers each gate to the person in the conversation. To
keep several tasks moving, the person asks a session to coordinate them with
the `conveyor-coordinate` skill.

## 10. Verify the setup

After the setup steps, check each component the setup included and report
each result to the person (AC-3.7):

- **Server version.** `curl -fsS <server-url>/v1/version` reports the
  release, and `conveyord version` reports the installed binary on the host.
- **CLI sign-in.** `conveyor --server <server-url> auth status` names the
  intended server and the person's identity, and
  `conveyor --server <server-url> --workspace <workspace-id> config list`
  names the intended workspace.
- **MCP registrations.** For each tool, ask the person to open a new client
  session and confirm the registered connection lists Conveyor's tools; for
  Claude Code, `claude mcp list` reports each connection's state.
  For an OAuth registration, the person signs in from the client first.
  `conveyor mcp install --list` reports the registration on disk only.
- **Repository guidance.** For each finished install task, read the context line
  that its agent reported, as section 8.3 describes. Only `context verified`
  with no ending shows that the server confirmed the recorded server and
  workspace in that run.
  Do not run `conveyor repo init` on the base branch to check this.

A healthy server and a sign-in do not prove that agents can deliver. Suggest
a first small task, such as the repository's install task, worked in an agent
session as section 9 describes, as the end-to-end check.

## 11. Extend an existing setup

When a setup already exists, read the current state with section 2 first,
perform only the steps the requested change needs, and leave unrelated
configuration unchanged (AC-4.1). Present a summary of only those steps, as
in section 5.

| Change | Sections |
|---|---|
| Add a team workspace | 8.2, then 8.3 and 8.4 |
| Add a repository | 8.3, then the GitHub App installation in 6.5 |
| Invite a person | 8.4 |
| Connect another agent tool | 7.2 with `--tool` |
| Choose or change the worktree location | 9 |
| Upgrade | 1 on every machine, then restart the server; rerun `conveyor skills install` |

The installer never deletes an installed file. `conveyor skills install`
writes only the files the current release ships, so a skill file that an
earlier release installed and the current release no longer ships stays behind
after an upgrade. A leftover in a skills directory carries a
`conveyor:skills-install` marker that names an older version than the refreshed
files beside it, or carries no marker at all. A file without a marker can also
be the person's own skill, so show the person each candidate. The person
removes leftovers by hand.

### Join an existing factory from a new machine

A machine that joins hosts nothing: it needs no database, `conveyor init`,
or `conveyord install` (AC-4.2). Ask the person for the server URL, the
workspace ID, the repository names, and their invitation, then:

1. Install the CLI and skills (section 1).
2. Hand the person the invitation link to open, a password to set, and a
   personal access token to mint on **Settings** (section 6.5, items 1
   and 3).
3. Follow section 7.1 to sign in with the person's private token file and
   select the workspace.
4. Register MCP for each chosen tool (section 7.2).
5. Clone the repositories it will work on (section 7.3).
6. Record the worktree location (section 9).
7. Verify (section 10), skipping the server host checks.

## Reference

- [CLI reference](https://github.com/kidus-tiliksew/conveyor/blob/main/docs/cli.md)
- [Configuration](https://github.com/kidus-tiliksew/conveyor/blob/main/docs/configuration.md)
- [Authentication](https://github.com/kidus-tiliksew/conveyor/blob/main/docs/auth.md)
- [MCP reference](https://github.com/kidus-tiliksew/conveyor/blob/main/docs/mcp.md)
- [SingleStore operations](https://github.com/kidus-tiliksew/conveyor/blob/main/docs/singlestore.md)

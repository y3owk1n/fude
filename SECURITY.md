# Security policy

## Supported versions

Only the latest release receives security fixes.

| Version        | Supported |
| -------------- | --------- |
| Latest release | Yes       |
| Older releases | No        |

## Reporting a vulnerability

Do not open a public GitHub issue for a security vulnerability.

Report it privately through [GitHub Security Advisories](https://github.com/y3owk1n/fude/security/advisories/new) or contact [@y3owk1n](https://github.com/y3owk1n).

## Security model

### Config

`config.toml` is data, and nothing in it runs as code. The language
servers, formatters and debuggers it names are programs, and fude runs them
with your privileges.

### Plugins

A plugin is WebAssembly that runs in a wazero sandbox, with a time limit on
every call. It reaches only what the capabilities in its table grant.
`fude plugin add` shows them before it installs the plugin. Some grants reach
past the sandbox:

- `process` runs the programs its table lists
- `net` reaches the hosts its table lists
- `fs.write` writes under the project and the paths its table lists
- `keys` runs keys as typed, which may run any command
- `grammar` builds C that fude loads into its own process, outside the
  sandbox (D71)

A way for a plugin to do more than its grants allow is a vulnerability.

### Network

fude listens on no network address unless `fude share` or `fude relay`
asks it to. Clients attach over a unix socket, in `XDG_RUNTIME_DIR` or the
temporary directory.

`fude share` listens with TLS 1.3 on a self-signed certificate. The share
string carries the certificate's fingerprint and a 128-bit secret that
works once, and the host answers each guest before it gets in. A guest
edits only the project. A relay copies the TLS bytes and cannot read them.

`--web` serves on `127.0.0.1`, with a random token in the page's URL.

fude reaches the network to install plugins from their releases, to build
grammars with git and the `tree-sitter` CLI, and for a plugin with `net`.

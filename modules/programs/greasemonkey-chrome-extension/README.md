# greasemonkey-chrome-extension

This module builds the greasemonkey scripts into an unpacked Chrome
extension (Manifest V3). The scripts come from
`nx.programs.greasemonkey.scripts`, which `../qutebrowser/greasemonkey.nix`
sets. qutebrowser uses the same list.

Set `nx.programs.greasemonkeyChromeExtension.enable = true;` to install the
extension directory. The option is `false` by default.

## Extension path

On each switch, home-manager copies the extension to this path:

```
~/.local/share/greasemonkey-chrome-extension
```

The path does not change between switches. The files are copies, not links,
because Chrome does not run a content script file that is a symlink.

## Load the extension one time

Branded Chrome ignores `--load-extension`, so you must load the extension by
hand one time.

1. Open `chrome://extensions`.
2. Turn on "Developer mode".
3. Click "Load unpacked".
4. Select `~/.local/share/greasemonkey-chrome-extension`. In the file dialog,
   push Cmd+Shift+. to show hidden directories.

## Reload the extension after a switch

Chrome does not read the new files until you reload the extension.

1. Open `chrome://extensions`.
2. On the "Greasemonkey scripts (nixos-config)" card, click the reload
   button.
3. Reload the open tabs.

## How the generator maps the metadata

| Metadata key | Manifest value |
|---|---|
| `@match` | `matches` |
| `@include *` | `matches: ["<all_urls>"]` |
| `@include` with a glob | `include_globs`, with `matches: ["<all_urls>"]` |
| `@exclude` | `exclude_matches` for a match pattern, otherwise `exclude_globs` |
| `@run-at` | `run_at`. If the script has no `@run-at`, the value is `document_end` |

The generator ignores `@name`, `@namespace`, `@version`, `@description`,
`@author`, and `@grant`. If a script has a different key, the build fails.
The error message gives the script and the key.

The extension does not include a script that matches only `qute://` or
`about:` URLs, because Chrome cannot run a script on these URLs.

The `overrides` set in `default.nix` holds the settings that a metadata block
cannot give:

- `world = "MAIN"` for a script that reads page JavaScript or replaces page
  prototypes. The other scripts run in the isolated world. In that world, the
  page CSP does not apply to `fetch`.
- `matches` for a script with a regex `@include`. Chrome does not accept a
  regex. If a script has a regex `@include` and no `matches` override, the
  build fails.

Each script runs in its own function scope, with a `GM_addStyle` and a
`GM_log` shim. The manifest has no `permissions` key and no
`host_permissions` key.

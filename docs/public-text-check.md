# Checking public text

The public text check catches repository-specific text that is unsuitable
for public source and pull requests. Its rules are under
`.github/public-text/`. The denylist contains regular expressions, the
hash list covers names that should stay out of the repository, and the
allowlist limits exceptions to a matching path and text. The secrets check
runs separately.

| Input | What the command reads |
| --- | --- |
| No arguments | All tracked files as they are on disk. |
| `FILE...` | The specified tracked files. |
| `--staged` | Staged additions and changes as they are in the index. |
| `--commits RANGE` | Commit messages and attribution in the range. |
| `--text NAME FILE` | One named input such as the pull request title. |

Run `go run ./internal/tools/publictext` with the listed input. The commit and
named input options can repeat. The compiled utility uses exit status 0 when
the input passes, 1 when a rule matches and 2 when the check can't run.
`go run` maps every nonzero child status to shell status 1 and prints the
child's status in its diagnostic.

Commit authors and committers use only the rules for automated attribution.
Commit messages and other named text use the full check. A hashed name
matches the whole name or a run of complete hyphen or dot-separated parts,
with the separator that follows when it belongs to the rule. This catches
a name in a longer compound or a host under a subdomain. Use
`--hash NAME FLAGS WORD` to produce a hash-list entry without recording
the literal word.

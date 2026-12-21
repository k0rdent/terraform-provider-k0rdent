# Checking public text

The public text check catches repository-specific text that is unsuitable
for public source and pull requests. Its rules are under
`.github/public-text/`. The denylist contains regular expressions, the
hash list covers names that should stay out of the repository, and the
allowlist limits exceptions to a matching path and text.
To exempt an exact upstream line for a hashed repository name or a local word,
anchor the literal repository path and the literal complete line in the
`PATH:MATCH` allowlist. Use hexadecimal
regular-expression escapes for the private word in that line. The secrets check
runs separately.

CI checks private repository names against `.github/public-text/hashed.txt`
on pushes and pull requests, including those from forks and Dependabot.
The workflows need no private word list secret. Matches for private repository
names are reported by location and rule, without the matched text.

For extra coverage locally, keep an untracked word file outside the checkout
and set `PUBLIC_TEXT_PRIVATE_WORDS_FILE` to its path. You can also set
`PUBLIC_TEXT_PRIVATE_WORDS` to the list directly, one name per line. When set,
the inline list takes precedence over the file. Both inputs are optional.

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

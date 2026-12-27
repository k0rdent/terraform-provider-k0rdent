# Qlty Go rule fixtures

`reference.sarif` is the raw output of Qlty v0.677.0. The parity test compares
every location for `function-parameters`, `boolean-logic` and `file-complexity`,
including the parameter counts and cognitive complexity scores in the messages.
The Go files cover threshold boundaries, parameter grouping and comments,
boolean operator changes, nested control flow, labeled branches and recursive
calls with explicit type arguments.

`control.go` checks recursion with one and with multiple type arguments in the
Qlty file score. Qlty v0.677.0's score omits the `f[T](x)` call in
`single_argument.go`. The file stays below the reporting threshold. A focused
test checks that the Go AST scorer counts that recursive call.

Run from the repository root with Qlty v0.677.0 on `PATH`. Copy the fixtures to
a temporary Git repository so Qlty's default `testdata` exclusion does not apply.

```sh
fixture_dir="$PWD/internal/tools/measure/testdata/qlty"
(
    set -eu
    scratch=$(mktemp -d)
    trap 'rm -rf "$scratch"' EXIT
    cp "$fixture_dir"/*.go "$scratch/"
    cd "$scratch"
    git init -q
    git add -- *.go
    mkdir .qlty
    cat > .qlty/qlty.toml <<'TOML'
config_version = "0"

[[source]]
name = "default"
default = true
TOML
    qlty smells --all --sarif --no-snippets --no-upgrade-check > "$fixture_dir/reference.sarif"
)
```

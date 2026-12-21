# Sonar Go cyclomatic fixtures

`reference.tsv` is the output of `SonarCyclomaticFunctions.java` for these files. The probe runs the cyclomatic visitor of Sonar's Go analyzer 1.47.0.9174, the version in SonarQube 26.10.0.133078 that the peer ranking used. `F` rows hold the columns of the ranking's per-file receipts: the file's cyclomatic total, its named functions, every function node including function literals, the named functions over 15 and the sum of all function node scores. `N` rows hold each function node's line, name (`-` for a function literal), score and whether it has a body. The cyclomatic test compares the measure's Go rule with every row.

The fixtures cover each node Sonar adds a point for and the ones it doesn't: `else if` chains, every loop form, switch and type switch cases, defaults, select cases, jumps, `&&` and `||` at any depth, function literals inside and outside named functions, methods, generics, a declaration with no body and the 15 and 16 boundary. Sonar gives a select case no point, where gocyclo adds one, so `selectCases` scores 1.

To regenerate it, set `SONAR_HOME` to an unpacked SonarQube 26.10.0.133078 and run this from the repository root with Java 21 on `PATH`. The probe writes its converter binary to the temporary folder.

```sh
fixture_dir="$PWD/internal/tools/measure/testdata/sonar"
lib="$SONAR_HOME/lib"
(
    set -eu
    work=$(mktemp -d)
    trap 'rm -rf "$work"' EXIT
    mkdir "$work/source"
    cp "$fixture_dir"/*.go "$work/source/"
    (cd "$work/source" && ls -- *.go) > "$work/files.txt"
    java -cp "$lib/extensions/sonar-go-plugin-1.47.0.9174.jar:$lib/sonar-application-26.10.0.133078.jar:$lib/jdbc/mssql/slf4j-api-2.0.18.jar" \
        "$fixture_dir/SonarCyclomaticFunctions.java" "$work" > "$fixture_dir/reference.tsv"
)
```

The Go fixtures use a `.txt` suffix so the repository SonarQube job skips them.
Copy them with their `.go` names when regenerating the receipt.

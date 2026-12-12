# Changelog validation

See the [entry guide](../.changelog/README.md) for adding, checking and
rendering release notes.

The checker requires every line outside a release note fence to be blank.
A permissive parser can skip a misspelled, indented or unclosed fence and
render a release without that note. The renderer reads the same directory the
check validates. The release pull request moves the rendered entries out of
that directory, which is why the renderer can use those files without
computing a separate Git range.

The pull request check normally diffs from the merge base to the checked-out
head. When GitHub has checked out its test merge commit, the check compares
with that merge's first parent, which is the current base. A rerun can still
carry an older event base SHA. Using it for the test merge could attribute
another pull request's changes to this one. A renamed entry is checked as a
deletion and an addition.

Rendered sections put provider-wide notes first. Other notes sort by what
they change. Features sort by kind, then name.

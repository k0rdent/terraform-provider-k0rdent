package execpath

import (
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
)

const gitEndOfOptions = "--end-of-options"

type gitOptions struct {
	flags  []string
	values []string // Long options used with an attached value.
	short  string
}

var gitOperations = map[string]gitOptions{
	"add":          {short: "A"},
	"archive":      {},
	"cat-file":     {flags: []string{"--batch=%(objecttype)"}},
	"check-ignore": {},
	"diff": {
		flags:  []string{"--cached", "--no-ext-diff", "--name-only", "--name-status", "--no-renames"},
		values: []string{"--diff-filter"},
		short:  "Mz",
	},
	"diff-tree": {
		flags: []string{"-r", "--stdin", "--no-commit-id", "--no-renames", "--no-ext-diff", "--name-only", "--raw", "--root", "--cc", "--first-parent", gitEndOfOptions},
		short: "mz",
	},
	"for-each-ref": {values: []string{"--contains", "--format"}},
	"hash-object":  {},
	"log":          {flags: []string{"-1", gitEndOfOptions}, values: []string{"--format"}, short: "z"},
	"ls-files":     {flags: []string{"--cached", "--others", "--exclude-standard"}, short: "z"},
	"merge-base":   {flags: []string{"--is-ancestor"}},
	"merge-tree":   {flags: []string{"--write-tree", "--no-messages"}},
	"rev-list":     {flags: []string{"--parents", "--first-parent", gitEndOfOptions}, short: "n"},
	"rev-parse":    {flags: []string{"--show-toplevel", "--verify", "--quiet", gitEndOfOptions}},
	"show-ref":     {flags: []string{"--verify", "--quiet"}},
	"status":       {flags: []string{"--porcelain"}, values: []string{"--untracked-files"}},
}

// CheckGitOperation allows the Git subcommands and flags used by production
// callers. Each caller still checks operand positions and value semantics.
func CheckGitOperation(args []string) error {
	if len(args) == 0 {
		return errors.New("missing Git operation")
	}
	options, ok := gitOperations[args[0]]
	if !ok {
		return fmt.Errorf("unsupported Git operation %q", args[0])
	}
	for rest := args[1:]; len(rest) > 0; {
		arg := rest[0]
		rest = rest[1:]
		if arg == "--" || (arg == gitEndOfOptions && slices.Contains(options.flags, arg)) {
			break
		}
		var err error
		rest, err = options.checkArgument(arg, rest)
		if err != nil {
			return err
		}
	}
	return nil
}

func (options gitOptions) checkArgument(arg string, rest []string) ([]string, error) {
	if arg == "-" || !strings.HasPrefix(arg, "-") || slices.Contains(options.flags, arg) {
		return rest, nil
	}
	if strings.HasPrefix(arg, "--") {
		flag, _, attached := strings.Cut(arg, "=")
		if attached && slices.Contains(options.values, flag) {
			return rest, nil
		}
		return nil, fmt.Errorf("unsupported Git option %q", arg)
	}
	return options.checkShort(arg, rest)
}

func (options gitOptions) checkShort(arg string, rest []string) ([]string, error) {
	for i, flag := range arg[1:] {
		if !strings.ContainsRune(options.short, flag) {
			return nil, fmt.Errorf("unsupported Git option -%c in %q", flag, arg)
		}
		value := arg[i+2:]
		switch flag {
		case 'n': // Git consumes the rest of the word or the next argument.
			if value == "" && len(rest) > 0 {
				value, rest = rest[0], rest[1:]
			}
			if _, err := strconv.ParseInt(value, 10, 64); err != nil {
				return nil, fmt.Errorf("invalid Git -n value %q", value)
			}
			return rest, nil
		case 'M': // The optional similarity threshold is attached.
			if value == "" {
				return rest, nil
			}
			digits := strings.Replace(strings.TrimSuffix(value, "%"), ".", "", 1)
			if _, err := strconv.ParseUint(digits, 10, 64); err != nil {
				return nil, fmt.Errorf("invalid Git -M value %q", value)
			}
			return rest, nil
		}
	}
	return rest, nil
}

// GitObjectID parses one full SHA-1 or SHA-256 ID from Git output.
func GitObjectID(raw string) (string, error) {
	id := strings.TrimSpace(raw)
	if len(id) == 40 || len(id) == 64 {
		if _, err := hex.DecodeString(id); err == nil {
			return id, nil
		}
	}
	return "", fmt.Errorf("invalid Git object ID %q", id)
}

// GitObjectIDs validates a whitespace-delimited list of full IDs.
func GitObjectIDs(raw string) ([]string, error) {
	ids := strings.Fields(raw)
	for _, id := range ids {
		if _, err := GitObjectID(id); err != nil {
			return nil, err
		}
	}
	return ids, nil
}

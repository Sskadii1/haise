package execsec

import (
	"fmt"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

type OperationTemplate struct {
	ID          OperationID
	Binary      string
	FixedArgs   []string
	FixtureOnly bool
}

var registeredOps = map[OperationID]OperationTemplate{
	OpGoTest: {
		ID:        OpGoTest,
		Binary:    "go",
		FixedArgs: []string{"test"},
	},
	OpGoVet: {
		ID:        OpGoVet,
		Binary:    "go",
		FixedArgs: []string{"vet"},
	},
	OpGoBuild: {
		ID:        OpGoBuild,
		Binary:    "go",
		FixedArgs: []string{"build"},
	},
	OpPythonPytest: {
		ID:        OpPythonPytest,
		Binary:    "python3",
		FixedArgs: []string{"-m", "pytest"},
	},
	OpRustCargoTest: {
		ID:        OpRustCargoTest,
		Binary:    "cargo",
		FixedArgs: []string{"test"},
	},
	OpNodeTest: {
		ID:        OpNodeTest,
		Binary:    "node",
		FixedArgs: []string{"--test"},
	},
	OpFSFileExists: {
		ID:        OpFSFileExists,
		Binary:    "test",
		FixedArgs: []string{"-f"},
	},
	OpFixtureExec: {
		ID:          OpFixtureExec,
		Binary:      "fixture",
		FixedArgs:   nil,
		FixtureOnly: true,
	},
}

var (
	safePkgPattern   = regexp.MustCompile(`^(\.|(\./)?[A-Za-z0-9_./-]+)$`)
	safeIdentPattern = regexp.MustCompile(`^[A-Za-z0-9_.:/*^$+-]+$`)
	shellMetaChars   = ";|&`$><(){}\\'\""
)

// LookupOperation returns a registered operation template if defined.
func LookupOperation(id OperationID) (OperationTemplate, bool) {
	t, ok := registeredOps[id]
	return t, ok
}

// ParseLegacyVerificationCommand converts restricted verification command strings into structured haise.exec.v1 requests.
// Arbitrary shell commands, pipes, chaining, redirects, quotes, and unregistered binaries fail closed with ErrPolicyDenied.
func ParseLegacyVerificationCommand(raw string) (OperationID, []string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", nil, fmt.Errorf("%w: empty verification command", ErrPolicyDenied)
	}
	if strings.ContainsAny(trimmed, "\x00\r\n\t") || strings.ContainsAny(trimmed, shellMetaChars) {
		return "", nil, fmt.Errorf("%w: %w: shell metacharacters or control characters are forbidden", ErrPolicyDenied, ErrLegacyUnsupported)
	}

	fields := strings.Fields(trimmed)
	if len(fields) == 0 {
		return "", nil, fmt.Errorf("%w: empty verification command", ErrPolicyDenied)
	}

	var op OperationID
	var args []string

	switch {
	case len(fields) >= 2 && fields[0] == "go" && fields[1] == "test":
		op = OpGoTest
		args = append([]string{}, fields[2:]...)
	case len(fields) >= 2 && fields[0] == "go" && fields[1] == "vet":
		op = OpGoVet
		args = append([]string{}, fields[2:]...)
	case len(fields) >= 2 && fields[0] == "go" && fields[1] == "build":
		op = OpGoBuild
		args = append([]string{}, fields[2:]...)
	case len(fields) >= 1 && fields[0] == "pytest":
		op = OpPythonPytest
		args = append([]string{}, fields[1:]...)
	case len(fields) >= 3 && fields[0] == "python3" && fields[1] == "-m" && fields[2] == "pytest":
		op = OpPythonPytest
		args = append([]string{}, fields[3:]...)
	case len(fields) >= 2 && fields[0] == "cargo" && fields[1] == "test":
		op = OpRustCargoTest
		args = append([]string{}, fields[2:]...)
	case len(fields) >= 2 && fields[0] == "node" && fields[1] == "--test":
		op = OpNodeTest
		args = append([]string{}, fields[2:]...)
	case len(fields) == 3 && fields[0] == "test" && fields[1] == "-f":
		op = OpFSFileExists
		args = []string{fields[2]}
	default:
		return "", nil, fmt.Errorf("%w: %w: command %q is not a registered haise.exec.v1 operation", ErrPolicyDenied, ErrLegacyUnsupported, fields[0])
	}

	if err := validateOperationSyntax(op, args); err != nil {
		return "", nil, err
	}
	return op, args, nil
}

func resolveTemplateExecutable(tmpl OperationTemplate) (string, error) {
	if tmpl.FixtureOnly {
		return "fixture", nil
	}
	p, err := exec.LookPath(tmpl.Binary)
	if err != nil {
		return "", fmt.Errorf("%w: toolchain binary %q not available on host: %v", ErrSandboxBlocker, tmpl.Binary, err)
	}
	return p, nil
}

func validateOperationArgs(op OperationID, args []string, workspaceRoot string) error {
	if err := validateOperationSyntax(op, args); err != nil {
		return err
	}
	// Resolve file/path targets strictly within workspaceRoot when workspaceRoot is provided.
	switch op {
	case OpFSFileExists:
		if workspaceRoot != "" {
			if _, _, err := ValidateWorkspaceSubpath(workspaceRoot, args[0], false); err != nil {
				return err
			}
		}
	case OpNodeTest:
		for _, a := range args {
			if workspaceRoot != "" {
				if _, _, err := ValidateWorkspaceSubpath(workspaceRoot, a, false); err != nil {
					return err
				}
			}
		}
	case OpGoTest, OpGoVet, OpGoBuild:
		for _, a := range args {
			if strings.HasPrefix(a, "-") || a == "./..." || a == "." {
				continue
			}
			check := strings.TrimSuffix(a, "/...")
			if workspaceRoot != "" && (strings.Contains(check, "/") || strings.HasSuffix(check, ".go")) {
				if _, _, err := ValidateWorkspaceSubpath(workspaceRoot, check, true); err != nil {
					return err
				}
			}
		}
	case OpPythonPytest:
		for _, a := range args {
			if strings.HasPrefix(a, "-") {
				continue
			}
			// Strip optional ::test_name suffix before validating file path.
			filePart := strings.SplitN(a, "::", 2)[0]
			if workspaceRoot != "" && filePart != "" {
				if _, _, err := ValidateWorkspaceSubpath(workspaceRoot, filePart, true); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func validateOperationSyntax(op OperationID, args []string) error {
	for _, a := range args {
		if err := validateRawToken(a); err != nil {
			return err
		}
	}

	switch op {
	case OpGoTest:
		return validateGoTestArgs(args)
	case OpGoVet:
		return validateGoVetArgs(args)
	case OpGoBuild:
		return validateGoBuildArgs(args)
	case OpPythonPytest:
		return validatePytestArgs(args)
	case OpRustCargoTest:
		return validateCargoTestArgs(args)
	case OpNodeTest:
		return validateNodeTestArgs(args)
	case OpFSFileExists:
		if len(args) != 1 || strings.HasPrefix(args[0], "-") {
			return fmt.Errorf("%w: fs.file_exists requires exactly one relative file path", ErrPolicyDenied)
		}
		return validateSafeRelPathSyntax(args[0], false)
	case OpFixtureExec:
		return nil
	default:
		return fmt.Errorf("%w: unregistered operation %q", ErrPolicyDenied, op)
	}
}

func validateRawToken(tok string) error {
	if tok == "" {
		return fmt.Errorf("%w: empty argument token rejected", ErrPolicyDenied)
	}
	if strings.ContainsAny(tok, "\x00\r\n\t") || strings.ContainsAny(tok, shellMetaChars) {
		return fmt.Errorf("%w: forbidden characters in argument %q", ErrPolicyDenied, tok)
	}
	return nil
}

func normalizeFlagName(arg string) (name string, hasVal bool, val string) {
	trim := strings.TrimPrefix(arg, "--")
	if trim == arg {
		trim = strings.TrimPrefix(arg, "-")
	}
	if idx := strings.IndexByte(trim, '='); idx >= 0 {
		return trim[:idx], true, trim[idx+1:]
	}
	return trim, false, ""
}

func validateGoTestArgs(args []string) error {
	banned := map[string]bool{
		"exec": true, "toolexec": true, "vettool": true, "modfile": true, "overlay": true,
		"ldflags": true, "gcflags": true, "asmflags": true, "gccgoflags": true,
		"coverpkg": true, "o": true, "c": true, "cpuprofile": true, "memprofile": true,
		"blockprofile": true, "mutexprofile": true, "trace": true, "outputdir": true,
	}
	expectValueFor := ""
	for _, arg := range args {
		if expectValueFor != "" {
			if err := validateGoFlagValue(expectValueFor, arg); err != nil {
				return err
			}
			expectValueFor = ""
			continue
		}
		if strings.HasPrefix(arg, "-") {
			name, hasVal, val := normalizeFlagName(arg)
			if banned[name] {
				return fmt.Errorf("%w: flag -%s is forbidden on go.test", ErrPolicyDenied, name)
			}
			switch name {
			case "v", "race", "short", "json", "failfast":
				if hasVal && val != "true" && val != "false" {
					return fmt.Errorf("%w: invalid bool flag %q", ErrPolicyDenied, arg)
				}
			case "count", "run", "timeout", "parallel", "cpu", "p":
				if hasVal {
					if err := validateGoFlagValue(name, val); err != nil {
						return err
					}
				} else {
					expectValueFor = name
				}
			default:
				return fmt.Errorf("%w: flag -%s is not in go.test allowlist", ErrPolicyDenied, name)
			}
			continue
		}
		if err := validateSafeGoTarget(arg); err != nil {
			return err
		}
	}
	if expectValueFor != "" {
		return fmt.Errorf("%w: missing value for -%s", ErrPolicyDenied, expectValueFor)
	}
	return nil
}

func validateGoVetArgs(args []string) error {
	banned := map[string]bool{
		"vettool": true, "toolexec": true, "modfile": true, "overlay": true,
		"c": true, "flags": true,
	}
	for _, arg := range args {
		if strings.HasPrefix(arg, "-") {
			name, hasVal, val := normalizeFlagName(arg)
			if banned[name] {
				return fmt.Errorf("%w: flag -%s is forbidden on go.vet", ErrPolicyDenied, name)
			}
			if name == "v" && (!hasVal || val == "true" || val == "false") {
				continue
			}
			return fmt.Errorf("%w: flag -%s is not in go.vet allowlist", ErrPolicyDenied, name)
		}
		if err := validateSafeGoTarget(arg); err != nil {
			return err
		}
	}
	return nil
}

func validateGoBuildArgs(args []string) error {
	banned := map[string]bool{
		"toolexec": true, "modfile": true, "overlay": true, "ldflags": true,
		"gcflags": true, "asmflags": true, "o": true, "a": true, "n": true,
	}
	for _, arg := range args {
		if strings.HasPrefix(arg, "-") {
			name, hasVal, val := normalizeFlagName(arg)
			if banned[name] {
				return fmt.Errorf("%w: flag -%s is forbidden on go.build", ErrPolicyDenied, name)
			}
			if (name == "v" || name == "race") && (!hasVal || val == "true" || val == "false") {
				continue
			}
			return fmt.Errorf("%w: flag -%s is not in go.build allowlist", ErrPolicyDenied, name)
		}
		if err := validateSafeGoTarget(arg); err != nil {
			return err
		}
	}
	return nil
}

func validateGoFlagValue(name, val string) error {
	if !safeIdentPattern.MatchString(val) || strings.HasPrefix(val, "-") {
		return fmt.Errorf("%w: invalid value %q for -%s", ErrPolicyDenied, val, name)
	}
	switch name {
	case "count", "parallel", "cpu", "p":
		n, err := strconv.Atoi(val)
		if err != nil || n < 0 {
			return fmt.Errorf("%w: -%s requires non-negative integer, got %q", ErrPolicyDenied, name, val)
		}
	case "timeout":
		if _, err := time.ParseDuration(val); err != nil {
			return fmt.Errorf("%w: -timeout requires Go duration, got %q", ErrPolicyDenied, val)
		}
	}
	return nil
}

func validateSafeGoTarget(arg string) error {
	if !safePkgPattern.MatchString(arg) || filepath.IsAbs(arg) || strings.HasPrefix(arg, "/") {
		return fmt.Errorf("%w: invalid Go package target %q", ErrPolicyDenied, arg)
	}
	cleanCheck := strings.TrimSuffix(arg, "/...")
	if cleanCheck != "" && cleanCheck != "." {
		if err := validateSafeRelPathSyntax(cleanCheck, true); err != nil {
			return err
		}
	}
	return nil
}

func validatePytestArgs(args []string) error {
	banned := map[string]bool{
		"c": true, "rootdir": true, "o": true, "override-ini": true,
		"confcutdir": true, "p": true, "basetemp": true, "import-mode": true,
	}
	expectVal := ""
	for _, arg := range args {
		if expectVal != "" {
			if !safeIdentPattern.MatchString(arg) || strings.HasPrefix(arg, "-") {
				return fmt.Errorf("%w: invalid value %q for -%s", ErrPolicyDenied, arg, expectVal)
			}
			expectVal = ""
			continue
		}
		if strings.HasPrefix(arg, "-") {
			name, hasVal, val := normalizeFlagName(arg)
			if banned[name] {
				return fmt.Errorf("%w: flag -%s is forbidden on python.pytest", ErrPolicyDenied, name)
			}
			switch name {
			case "q", "v", "x":
				if hasVal {
					return fmt.Errorf("%w: unexpected value on flag %q", ErrPolicyDenied, arg)
				}
			case "k", "maxfail":
				if hasVal {
					if !safeIdentPattern.MatchString(val) {
						return fmt.Errorf("%w: invalid value %q for %s", ErrPolicyDenied, val, name)
					}
				} else {
					expectVal = name
				}
			default:
				return fmt.Errorf("%w: flag -%s is not in python.pytest allowlist", ErrPolicyDenied, name)
			}
			continue
		}
		filePart := strings.SplitN(arg, "::", 2)[0]
		if filePart != "" {
			if err := validateSafeRelPathSyntax(filePart, true); err != nil {
				return err
			}
		}
	}
	if expectVal != "" {
		return fmt.Errorf("%w: missing value for -%s", ErrPolicyDenied, expectVal)
	}
	return nil
}

func validateCargoTestArgs(args []string) error {
	banned := map[string]bool{
		"manifest-path": true, "target-dir": true, "config": true, "Z": true,
	}
	expectTestName := false
	for _, arg := range args {
		if expectTestName {
			if !safeIdentPattern.MatchString(arg) || strings.HasPrefix(arg, "-") {
				return fmt.Errorf("%w: invalid test filter %q", ErrPolicyDenied, arg)
			}
			expectTestName = false
			continue
		}
		if strings.HasPrefix(arg, "-") {
			name, hasVal, val := normalizeFlagName(arg)
			if banned[name] {
				return fmt.Errorf("%w: flag %s is forbidden on rust.cargo_test", ErrPolicyDenied, name)
			}
			switch name {
			case "lib", "bins", "tests", "quiet", "verbose", "offline":
				if hasVal {
					return fmt.Errorf("%w: unexpected value on flag %q", ErrPolicyDenied, arg)
				}
			case "test":
				if hasVal {
					if !safeIdentPattern.MatchString(val) {
						return fmt.Errorf("%w: invalid --test value %q", ErrPolicyDenied, val)
					}
				} else {
					expectTestName = true
				}
			default:
				return fmt.Errorf("%w: flag %q is not in rust.cargo_test allowlist", ErrPolicyDenied, arg)
			}
			continue
		}
		if !safeIdentPattern.MatchString(arg) {
			return fmt.Errorf("%w: invalid cargo test target %q", ErrPolicyDenied, arg)
		}
	}
	if expectTestName {
		return fmt.Errorf("%w: missing value for --test", ErrPolicyDenied)
	}
	return nil
}

func validateNodeTestArgs(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("%w: node.test requires at least one relative test path", ErrPolicyDenied)
	}
	for _, arg := range args {
		if strings.HasPrefix(arg, "-") {
			return fmt.Errorf("%w: flags are forbidden on node.test (%q)", ErrPolicyDenied, arg)
		}
		if err := validateSafeRelPathSyntax(arg, false); err != nil {
			return err
		}
	}
	return nil
}

func validateSafeRelPathSyntax(rel string, allowDot bool) error {
	if rel == "" || filepath.IsAbs(rel) || strings.HasPrefix(rel, "/") || strings.ContainsRune(rel, '\\') {
		return fmt.Errorf("%w: %w: path %q must be workspace-relative", ErrPolicyDenied, ErrPathTraversal, rel)
	}
	cleaned := filepath.Clean(rel)
	if cleaned == "." && !allowDot {
		return fmt.Errorf("%w: %w: path %q must target a file", ErrPolicyDenied, ErrPathTraversal, rel)
	}
	if cleaned == ".." || strings.HasPrefix(cleaned, ".."+string(filepath.Separator)) {
		return fmt.Errorf("%w: %w: path traversal rejected for %q", ErrPolicyDenied, ErrPathTraversal, rel)
	}
	return nil
}

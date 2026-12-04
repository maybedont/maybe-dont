package gateway

import (
	"regexp"
	"strings"
	"unicode"

	"mvdan.cc/sh/v3/expand"
	"mvdan.cc/sh/v3/syntax"
)

// Placeholders that replace masked CLI words in audit entries and logs.
const (
	maskedValue = "[value]"
	maskedEnv   = "[env]"
	// maskedCommand replaces a command word that can't be trusted to be a
	// command name, such as half of a quoted value after a failed parse.
	maskedCommand = "[command]"
)

// maxKeptSubcommands is how many leading subcommand words (e.g. "pr merge" in
// "gh pr merge") are kept after the command, so the audit log still shows
// what was run without recording free-form positional values.
const maxKeptSubcommands = 3

// minLongDigitWordLen is the length at which a subcommand-shaped word that
// holds a digit is treated as a key (hex, base32) rather than a subcommand.
// Short ones like "ec2", "s3" and "v2" are still kept.
const minLongDigitWordLen = 16

// credentialVerbs are subcommand words that are commonly followed by a secret
// ("vault login <token>", "mysqladmin password <pw>"). Once one is kept, no
// further words are kept as subcommands.
var credentialVerbs = map[string]bool{
	"auth":      true,
	"authtoken": true,
	"key":       true,
	"login":     true,
	"passwd":    true,
	"password":  true,
	"secret":    true,
	"token":     true,
	"unlock":    true,
}

var (
	// subcommandWord matches words that look like a subcommand. Most tokens
	// don't fit this shape (they start with a digit or hold uppercase, '_' or
	// symbols); isSubcommandWord also rejects long lowercase hex keys.
	subcommandWord = regexp.MustCompile(`^[a-z][a-z0-9-]{0,31}$`)

	// envAssignmentWord matches a shell "NAME=value" prefix such as
	// "GITHUB_TOKEN=... gh pr list".
	envAssignmentWord = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*=`)

	// plainCommandWord is the conservative shape a command word must have to
	// be trusted when the shell parser has failed.
	plainCommandWord = regexp.MustCompile(`^[A-Za-z0-9._/+-]+$`)
)

// unsafeCommandChars mark a command word that is likely part of a value that
// was split or misread (a quoted env value, an array assignment) rather than a
// command name.
const unsafeCommandChars = `"'[=`

// maskCLIArgv returns the command and arguments of argv with every argument
// value removed, for audit entries and logs that must not hold secrets.
//
// The masking is mostly positional: every value is masked except a short
// leading subcommand path, which is kept so the audit log shows what was run.
//   - Leading NAME=value words become "[env]" and the next word is the command.
//     A command word containing a quote, '[' or '=' becomes "[command]".
//   - Up to three leading lowercase subcommand words are kept ("gh pr merge").
//     Keeping stops after a credential verb ("vault login") and at a long word
//     holding a digit, which is more likely a key than a subcommand.
//   - Every later positional becomes "[value]".
//   - "--flag=v" becomes "--flag=[value]"; "-xVALUE" becomes "-x[value]", so
//     combined boolean flags like "-rf" lose their tail ("-r[value]").
//   - The word after "-x" or "--flag" is always masked, even if it starts with
//     a dash, which over-masks the next word after a boolean flag.
//
// The subcommand rule is the one place a secret can survive: a short lowercase
// secret in a subcommand slot of a command with no credential verb before it
// ("sometool hunter2") is kept.
//
// The masked "[env]" markers are returned at the start of the arguments so
// cli.command is always the real command word.
func maskCLIArgv(argv []string) (command string, args []string) {
	args = []string{}
	i := 0
	for ; i < len(argv) && envAssignmentWord.MatchString(argv[i]); i++ {
		args = append(args, maskedEnv)
	}
	if i == len(argv) {
		return "", args
	}
	command = argv[i]
	if strings.ContainsAny(command, unsafeCommandChars) {
		command = maskedCommand
	}
	i++

	for kept := 0; i < len(argv) && kept < maxKeptSubcommands && isSubcommandWord(argv[i]); i++ {
		args = append(args, argv[i])
		kept++
		if credentialVerbs[argv[i]] {
			i++
			break
		}
	}

	valueExpected := false
	for ; i < len(argv); i++ {
		arg := argv[i]
		switch {
		case valueExpected:
			args = append(args, maskedValue)
			valueExpected = false
		case arg == "--":
			// End-of-options marker: structural, holds no value.
			args = append(args, arg)
		case strings.HasPrefix(arg, "--"):
			if name, _, found := strings.Cut(arg, "="); found {
				args = append(args, name+"="+maskedValue)
			} else {
				args = append(args, arg)
				valueExpected = true
			}
		case strings.HasPrefix(arg, "-") && len(arg) == 2:
			args = append(args, arg)
			valueExpected = true
		case strings.HasPrefix(arg, "-") && len(arg) > 2:
			args = append(args, arg[:2]+maskedValue)
		default:
			args = append(args, maskedValue)
		}
	}
	return command, args
}

// isSubcommandWord reports whether word may be kept as a subcommand.
func isSubcommandWord(word string) bool {
	if !subcommandWord.MatchString(word) {
		return false
	}
	return len(word) < minLongDigitWordLen || !strings.ContainsAny(word, "0123456789")
}

// maskCLIRequest masks a CLI request for logging. Requests from the intercept
// path are masked from the raw shell string, since their Command and Arguments
// come from a whitespace split that can cut a quoted value in half.
//
// A direct API caller may put a whole command line in Command
// ("gh auth login --with-token ..."). Masking that as one command word would
// record it verbatim, so a Command holding whitespace is parsed as a shell
// string and any Arguments are appended to its words.
func maskCLIRequest(req *CLIValidationRequest) (command string, args []string) {
	if req.rawShell != "" {
		return maskShellCommand(req.rawShell)
	}
	if !strings.ContainsFunc(req.Command, unicode.IsSpace) {
		return maskCLIArgv(append([]string{req.Command}, req.Arguments...))
	}
	argv, fallbackCommand, ok := shellArgv(req.Command)
	if !ok {
		return fallbackCommand, []string{}
	}
	return maskCLIArgv(append(argv, req.Arguments...))
}

// maskShellCommand masks a raw shell command string for audit entries.
//
// The string is parsed with shell quoting rules so a quoted value like
// -H "Authorization: Bearer ..." is one masked word. Anything that isn't a
// single simple command (pipes, lists, subshells, substitutions, heredocs,
// declarations like export) is recorded as only its first command word, since
// values can hide in places the argv rule doesn't cover. Unparseable input is
// treated the same way, but its first word is kept only if it is clearly a
// plain command name (see firstWordOfUnparsed).
//
// This parser is used for audit masking only. CEL still sees the
// whitespace-split view from parseShellCommand; issue #177 tracks moving CEL
// evaluation to real shell parsing.
func maskShellCommand(commandStr string) (command string, args []string) {
	argv, fallbackCommand, ok := shellArgv(commandStr)
	if !ok {
		return fallbackCommand, []string{}
	}
	return maskCLIArgv(argv)
}

// shellArgv parses commandStr and returns its unquoted words when it is a
// single simple command. Otherwise ok is false and fallbackCommand is the only
// part of it that is safe to record (see maskShellCommand).
func shellArgv(commandStr string) (argv []string, fallbackCommand string, ok bool) {
	file, err := syntax.NewParser().Parse(strings.NewReader(commandStr), "")
	if err != nil {
		return nil, firstWordOfUnparsed(commandStr), false
	}
	if argv, ok := simpleCommandArgv(file); ok {
		return argv, "", true
	}
	return nil, firstCommandWord(file), false
}

// simpleCommandArgv returns the unquoted words of file when it is exactly one
// plain command call, with env assignments rendered as NAME= words so
// maskCLIArgv records them as "[env]". Plain redirections are dropped since
// they aren't arguments.
func simpleCommandArgv(file *syntax.File) ([]string, bool) {
	if len(file.Stmts) != 1 {
		return nil, false
	}
	stmt := file.Stmts[0]
	if stmt.Negated || stmt.Background || stmt.Coprocess || stmt.Disown {
		return nil, false
	}
	call, ok := stmt.Cmd.(*syntax.CallExpr)
	if !ok {
		return nil, false
	}
	for _, redir := range stmt.Redirs {
		switch redir.Op {
		case syntax.Hdoc, syntax.DashHdoc, syntax.WordHdoc:
			return nil, false
		}
	}
	if containsNestedCommand(stmt) {
		return nil, false
	}

	argv := make([]string, 0, len(call.Assigns)+len(call.Args))
	for _, assign := range call.Assigns {
		if assign.Name == nil {
			return nil, false
		}
		argv = append(argv, assign.Name.Value+"=")
	}
	for _, word := range call.Args {
		lit, err := expand.Literal(literalExpandConfig, word)
		if err != nil {
			return nil, false
		}
		argv = append(argv, lit)
	}
	return argv, true
}

// literalExpandConfig unquotes words without reading the gateway's
// environment: a parameter like $TOKEN is kept as the text "$TOKEN".
var literalExpandConfig = &expand.Config{
	Env: expand.FuncEnviron(func(name string) string { return "$" + name }),
}

// containsNestedCommand reports whether node runs another command inside it
// (command or process substitution, or a nested statement).
func containsNestedCommand(node syntax.Node) bool {
	found := false
	syntax.Walk(node, func(n syntax.Node) bool {
		switch n.(type) {
		case *syntax.CmdSubst, *syntax.ProcSubst, *syntax.Subshell, *syntax.Block:
			found = true
		}
		return !found
	})
	return found
}

// firstCommandWord returns the first command name in a parsed script, skipping
// env assignments. Command words that aren't plain literals return "" rather
// than risk recording a substitution's contents.
func firstCommandWord(file *syntax.File) string {
	word := ""
	syntax.Walk(file, func(n syntax.Node) bool {
		if word != "" {
			return false
		}
		switch cmd := n.(type) {
		case *syntax.CallExpr:
			if len(cmd.Args) > 0 {
				word = cmd.Args[0].Lit()
				return false
			}
		case *syntax.DeclClause:
			if cmd.Variant != nil {
				word = cmd.Variant.Value
				return false
			}
		}
		return true
	})
	if strings.ContainsAny(word, unsafeCommandChars) {
		return maskedCommand
	}
	return word
}

// firstWordOfUnparsed returns the first command word of input the shell
// parser rejects. Without a parse, quoting can't be trusted: a quoted env value
// may span several whitespace fields. So the first non-assignment field is
// returned only if no earlier field holds a quote or '[' and the field itself
// looks like a plain command name; otherwise it returns maskedCommand.
func firstWordOfUnparsed(commandStr string) string {
	for _, field := range strings.Fields(commandStr) {
		if strings.ContainsAny(field, `"'[`) {
			return maskedCommand
		}
		if envAssignmentWord.MatchString(field) {
			continue
		}
		if plainCommandWord.MatchString(field) {
			return field
		}
		return maskedCommand
	}
	return ""
}

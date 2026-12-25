package contract

import (
	"bytes"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"unicode"
)

// DockerfileName is the module's Dockerfile at its path in the repo.
const DockerfileName = "Dockerfile"

// AllowedSyntax is the only "# syntax=" parser directive a module's Dockerfile may carry. The deployer pins it to
// a digest before it builds.
const AllowedSyntax = "docker/dockerfile:1"

// maxDockerfileBytes caps the Dockerfile, as the deployer's builder does.
const maxDockerfileBytes = 1 << 20

var (
	reDirective = regexp.MustCompile(`^#[ \t]*([a-zA-Z][a-zA-Z0-9]*)[ \t]*=[ \t]*(.+?)[ \t]*$`)
	reHeredoc   = regexp.MustCompile(`^(\d*)<<(-?)([^<]*)$`)
	reUser      = regexp.MustCompile(`^([0-9]+)(:[0-9]+)?$`)
)

// instruction is one logical Dockerfile instruction, continuation lines joined.
type instruction struct {
	line  int      // the line it starts on, 1-based
	cmd   string   // upper-cased, e.g. "FROM"
	flags []string // the leading --flags, unquoted, as BuildKit splits them
	rest  string   // what follows the flags
}

// ValidateDockerfile checks a module's Dockerfile statically against the contract for manifest m: the only
// allowed "# syntax=" directive, a numeric non-zero USER in the final stage, EXPOSE of http.port in the final
// stage, and no RUN flags the deployer refuses (secret or ssh mounts, host network, insecure security mode,
// devices, and variables where the value must be literal), remote ADD sources and no FROM through a variable. The
// deployer checks the same rules again on the
// Dockerfile it builds (internal/deployer/build) and then the built image, so this is the early, readable part of
// the checks; keep the two in step.
func ValidateDockerfile(data []byte, m Manifest) []Problem {
	var ps problems
	if len(data) > maxDockerfileBytes {
		ps.add("dockerfile.size", "Dockerfile", "the Dockerfile is larger than %d KiB", maxDockerfileBytes>>10)
		return ps.list
	}
	directives, instrs := parseDockerfile(data)
	if v, ok := directives["syntax"]; ok && v != AllowedSyntax {
		ps.add("dockerfile.syntax", "Dockerfile:1", "# syntax= may only be %s, got %q", AllowedSyntax, v)
	}

	final := -1
	for i, in := range instrs {
		if in.cmd == "FROM" {
			final = i
			// The deployer reads every base image's ONBUILD triggers before it builds, so it must know the image:
			// a FROM through a variable (ARG E=a, FROM ${E}) is refused there (build.base), and here in the same words.
			if words := strings.Fields(in.rest); len(words) > 0 && strings.Contains(words[0], "$") {
				ps.add("dockerfile.base", fmt.Sprintf("Dockerfile:%d", in.line), "FROM names its image through a "+
					"variable; name it literally, so the deployer can check it for ONBUILD triggers")
			}
		}
		if in.cmd == "ADD" {
			for _, msg := range addProblems(in) {
				ps.add("dockerfile.add", fmt.Sprintf("Dockerfile:%d", in.line), "%s", msg)
			}
		}
		if in.cmd == "RUN" {
			for _, f := range in.flags {
				for _, msg := range runFlagProblems(f) {
					ps.add("dockerfile.run", fmt.Sprintf("Dockerfile:%d", in.line), "%s", msg)
				}
			}
		}
	}
	if final < 0 {
		ps.add("dockerfile.from", "Dockerfile", "has no FROM instruction")
		return ps.list
	}

	var user *instruction
	exposed := false
	for i := final; i < len(instrs); i++ {
		in := instrs[i]
		switch in.cmd {
		case "USER":
			user = &instrs[i]
		case "EXPOSE":
			exposed = exposed || exposes(in.rest, m.HTTP.Port)
		}
	}
	switch {
	case user == nil:
		ps.add("dockerfile.user", "Dockerfile", "the final stage must set USER to a numeric non-zero uid")
	case !numericNonRoot(strings.TrimSpace(user.rest)):
		ps.add("dockerfile.user", fmt.Sprintf("Dockerfile:%d", user.line),
			"USER must be a numeric non-zero uid (optionally :gid), got %q", strings.TrimSpace(user.rest))
	}
	if !exposed {
		ps.add("dockerfile.expose", "Dockerfile", "the final stage must EXPOSE http.port %d", m.HTTP.Port)
	}
	return ps.list
}

// parseDockerfile returns the parser directives (lower-cased names) and the instructions of a Dockerfile. It
// follows BuildKit's parser closely enough for the checks: parser directives, comments, the escape character,
// continuation lines (joined without a separator, as BuildKit does), heredoc bodies and builder flags. It is a
// copy of the deployer's parser (internal/deployer/build), kept in this package because pkg/contract is public
// and vendored into modules.
func parseDockerfile(data []byte) (map[string]string, []instruction) {
	data = bytes.TrimPrefix(data, []byte("\xef\xbb\xbf"))
	lines := strings.Split(strings.ReplaceAll(string(data), "\r\n", "\n"), "\n")
	directives := map[string]string{}
	var instrs []instruction
	escape := `\`

	i := 0
	for ; i < len(lines); i++ {
		m := reDirective.FindStringSubmatch(lines[i])
		if m == nil {
			break
		}
		name := strings.ToLower(m[1])
		if name != "syntax" && name != "escape" && name != "check" {
			break // an unknown directive is a comment, and it ends the directives
		}
		if _, dup := directives[name]; dup {
			break
		}
		directives[name] = m[2]
		if name == "escape" && (m[2] == "`" || m[2] == `\`) {
			escape = m[2]
		}
	}
	continuation := regexp.MustCompile(regexp.QuoteMeta(escape) + `[ \t]*$`)

	for i < len(lines) {
		start := i
		line := strings.TrimLeft(lines[i], " \t")
		i++
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		joined, more := trimContinuation(line, continuation)
		for more && i < len(lines) {
			next := lines[i]
			i++
			trimmed := strings.TrimLeft(next, " \t")
			if strings.HasPrefix(trimmed, "#") || trimmed == "" {
				continue // comments and empty lines inside a continued instruction are dropped
			}
			var part string
			part, more = trimContinuation(next, continuation)
			joined += part
		}
		in := newInstruction(start+1, joined)
		if in.cmd == "" {
			continue
		}
		instrs = append(instrs, in)
		// Heredoc bodies follow the instruction; skip them so they are never read as instructions.
		for _, h := range heredocs(in) {
			for i < len(lines) {
				body := strings.TrimSuffix(lines[i], "\r")
				i++
				if h.chomp {
					body = strings.TrimLeft(body, "\t")
				}
				if body == h.name {
					break
				}
			}
		}
	}
	return directives, instrs
}

func trimContinuation(line string, re *regexp.Regexp) (string, bool) {
	if re.MatchString(line) {
		return re.ReplaceAllString(line, ""), true
	}
	return line, false
}

func newInstruction(n int, line string) instruction {
	cmd, rest := splitWord(strings.TrimSpace(line))
	in := instruction{line: n, cmd: strings.ToUpper(cmd)}
	if in.cmd == "ONBUILD" {
		// An ONBUILD trigger runs in images built FROM this one, not here; keep it whole for its heredocs.
		in.rest = strings.TrimSpace(rest)
		return in
	}
	in.rest, in.flags = extractFlags(rest)
	return in
}

// splitWord splits s at its first white space.
func splitWord(s string) (string, string) {
	if j := strings.IndexFunc(s, unicode.IsSpace); j >= 0 {
		return s[:j], s[j:]
	}
	return s, ""
}

// extractFlags splits the leading --flags off an instruction's arguments the way BuildKit does: quotes are removed,
// a backslash escapes the next character, and a bare "--" ends the flags.
func extractFlags(line string) (string, []string) {
	const (
		inSpaces = iota
		inWord
		inQuote
	)
	var words []string
	phase, word, quote, blankOK := inSpaces, "", byte(0), false
	for pos := 0; pos <= len(line); pos++ {
		var ch byte
		if pos != len(line) {
			ch = line[pos]
		}
		if phase == inSpaces {
			if pos == len(line) {
				break
			}
			if unicode.IsSpace(rune(ch)) {
				continue
			}
			if ch != '-' || pos+1 == len(line) || line[pos+1] != '-' {
				return line[pos:], words
			}
			phase = inWord
		}
		if pos == len(line) {
			if word != "--" && (blankOK || word != "") {
				words = append(words, word)
			}
			break
		}
		if phase == inWord {
			switch {
			case unicode.IsSpace(rune(ch)):
				phase = inSpaces
				if word == "--" {
					return line[pos:], words
				}
				if blankOK || word != "" {
					words = append(words, word)
				}
				word, blankOK = "", false
				continue
			case ch == '\'' || ch == '"':
				quote, blankOK, phase = ch, true, inQuote
				continue
			case ch == '\\':
				if pos+1 == len(line) {
					continue
				}
				pos++
				ch = line[pos]
			}
			word += string(ch)
			continue
		}
		// inQuote
		if ch == quote {
			phase = inWord
			continue
		}
		if ch == '\\' {
			if pos+1 == len(line) {
				phase = inWord
				continue
			}
			pos++
			ch = line[pos]
		}
		word += string(ch)
	}
	return "", words
}

type heredoc struct {
	name  string
	chomp bool
}

// heredocs returns the heredocs an instruction opens, in order. Only RUN, COPY and ADD (also under ONBUILD) take
// them, and only unquoted words starting with "<<" open one.
func heredocs(in instruction) []heredoc {
	cmd, rest := in.cmd, in.rest
	if cmd == "ONBUILD" {
		cmd, rest = splitWord(rest)
		cmd = strings.ToUpper(cmd)
	}
	switch cmd {
	case "RUN", "COPY", "ADD":
	default:
		return nil
	}
	if !strings.Contains(rest, "<<") {
		return nil
	}
	var out []heredoc
	for _, w := range shellWords(rest) {
		m := reHeredoc.FindStringSubmatch(w)
		if m == nil {
			continue
		}
		name := strings.Trim(m[3], `"'`)
		if name == "" {
			continue
		}
		out = append(out, heredoc{name: name, chomp: m[2] == "-"})
	}
	return out
}

// shellWords splits s on unquoted white space and keeps quotes, so a quoted "<<X" is not a heredoc word.
func shellWords(s string) []string {
	var words []string
	var cur strings.Builder
	quote := byte(0)
	inWord := false
	for i := 0; i < len(s); i++ {
		ch := s[i]
		switch {
		case quote != 0:
			cur.WriteByte(ch)
			if ch == quote {
				quote = 0
			} else if ch == '\\' && quote == '"' && i+1 < len(s) {
				i++
				cur.WriteByte(s[i])
			}
		case ch == '\'' || ch == '"':
			quote, inWord = ch, true
			cur.WriteByte(ch)
		case ch == '\\' && i+1 < len(s):
			inWord = true
			cur.WriteByte(ch)
			i++
			cur.WriteByte(s[i])
		case unicode.IsSpace(rune(ch)):
			if inWord {
				words = append(words, cur.String())
				cur.Reset()
				inWord = false
			}
		default:
			inWord = true
			cur.WriteByte(ch)
		}
	}
	if inWord {
		words = append(words, cur.String())
	}
	return words
}

func numericNonRoot(user string) bool {
	g := reUser.FindStringSubmatch(user)
	if g == nil {
		return false
	}
	uid, err := strconv.ParseUint(g[1], 10, 32)
	return err == nil && uid != 0
}

// exposes reports whether the arguments of an EXPOSE instruction include TCP port p.
func exposes(args string, p int) bool {
	for _, f := range strings.Fields(args) {
		spec, proto, _ := strings.Cut(f, "/")
		if proto != "" && !strings.EqualFold(proto, "tcp") {
			continue
		}
		lo, hi, isRange := strings.Cut(spec, "-")
		a, err := strconv.Atoi(lo)
		if err != nil {
			continue
		}
		b := a
		if isRange {
			if b, err = strconv.Atoi(hi); err != nil {
				continue
			}
		}
		if a <= p && p <= b {
			return true
		}
	}
	return false
}

// runFlagProblems returns a message for each reason the deployer refuses one RUN flag (as "--name=value"). A cache
// mount is allowed here; the deployer only warns about it.
func runFlagProblems(flag string) []string {
	name, value, _ := strings.Cut(strings.TrimPrefix(flag, "--"), "=")
	switch name {
	case "network":
		if strings.Contains(value, "$") {
			return []string{"RUN --network must be literal"}
		}
		if strings.EqualFold(value, "host") {
			return []string{"RUN --network=host is not allowed"}
		}
	case "security":
		if !strings.EqualFold(value, "sandbox") {
			return []string{fmt.Sprintf("RUN --security=%s is not allowed", value)}
		}
	case "device":
		return []string{"RUN --device is not allowed"}
	case "mount":
		return mountProblems(value)
	}
	return nil
}

func mountProblems(value string) []string {
	r := csv.NewReader(strings.NewReader(value))
	r.FieldsPerRecord = -1
	fields, err := r.Read()
	if err != nil {
		return []string{fmt.Sprintf("RUN --mount cannot be read: %v", err)}
	}
	for _, f := range fields {
		k, v, ok := strings.Cut(f, "=")
		if !ok || !strings.EqualFold(strings.TrimSpace(k), "type") {
			continue
		}
		v = strings.ToLower(strings.TrimSpace(v))
		switch {
		case strings.Contains(v, "$"):
			return []string{"RUN --mount type must be literal"}
		case v == "secret" || v == "ssh":
			return []string{fmt.Sprintf("RUN --mount=type=%s is not allowed: the deployer passes no build secrets", v)}
		}
	}
	return nil
}

// addProblems returns a message for each remote source of an ADD instruction (http://, https://, git://, ssh://,
// git@host:path, a *.git URL), for each source that holds a "$", a quote or a backslash, and for --keep-git-dir.
// The build must not fetch anything the repo does not hold; use COPY, or download in a RUN step. A source through
// a variable (ARG U=...; ADD $U), quotes or an escape cannot be read statically, so it is refused as well.
// The deployer's check (internal/deployer/build) says the same.
func addProblems(in instruction) []string {
	var out []string
	for _, f := range in.flags {
		if name, _, _ := strings.Cut(strings.TrimPrefix(f, "--"), "="); strings.EqualFold(name, "keep-git-dir") {
			out = append(out, "ADD --keep-git-dir is not allowed: the build gets no remote sources")
		}
	}
	for _, w := range addSources(in.rest) {
		if lw := strings.ToLower(strings.Trim(w, `[]",'`)); remoteSource(lw) {
			out = append(out, fmt.Sprintf("ADD of a remote source (%s) is not allowed: COPY files from the repo", lw))
		} else if strings.ContainsAny(w, "$\"'\\") {
			out = append(out, fmt.Sprintf("ADD source %q has a variable, a quote or a backslash: "+
				"it cannot be checked, COPY files from the repo", w))
		}
	}
	return out
}

// addSources returns every word of an ADD instruction but its destination. The JSON form is read as JSON, so the
// quotes that delimit its strings are not the source's own; when it is not valid JSON the build reads it as shell
// words, and so does this.
func addSources(rest string) []string {
	var words []string
	if t := strings.TrimSpace(rest); strings.HasPrefix(t, "[") && json.Unmarshal([]byte(t), &words) != nil {
		words = nil
	}
	if words == nil {
		words = shellWords(rest)
	}
	if len(words) > 1 {
		words = words[:len(words)-1] // the last word is the destination
	}
	return words
}

func remoteSource(w string) bool {
	for _, p := range []string{"http://", "https://", "git://", "ssh://", "git@"} {
		if strings.HasPrefix(w, p) {
			return true
		}
	}
	base, _, _ := strings.Cut(w, "#")
	base, _, _ = strings.Cut(base, "?")
	return strings.HasSuffix(base, ".git")
}

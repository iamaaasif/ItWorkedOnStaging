package agent

import (
	"regexp"
	"slices"
	"strings"

	"github.com/iamaaasif/ItWorkedOnStaging/internal/wire"
)

var dotenvKey = regexp.MustCompile(`^[ \t]*(?:export[ \t]+)?([A-Za-z_][A-Za-z0-9_.]*)[ \t]*=[ \t]*`)

// dotenvItem is one variable and the bytes of the file it takes up.
type dotenvItem struct {
	key, value string
	from, to   int
}

// scanDotenv reads a .env file the way Compose does, except that it leaves
// variables inside values as they are.
func scanDotenv(text string) []dotenvItem {
	var out []dotenvItem
	for at := 0; at < len(text); {
		end := len(text)
		if i := strings.IndexByte(text[at:], '\n'); i >= 0 {
			end = at + i + 1
		}
		m := dotenvKey.FindStringSubmatchIndex(text[at:end])
		if m == nil {
			at = end
			continue
		}
		it := dotenvItem{key: text[at+m[2] : at+m[3]], from: at}
		rest := text[at+m[1]:]
		if rest != "" && (rest[0] == '"' || rest[0] == '\'') {
			if v, n, ok := quoted(rest); ok { // may run over several lines
				it.value = v
				end = at + m[1] + n
				if i := strings.IndexByte(text[end:], '\n'); i >= 0 {
					end += i + 1
				} else {
					end = len(text)
				}
				it.to = end
				out, at = append(out, it), end
				continue
			}
		}
		v := strings.TrimRight(text[at+m[1]:end], "\r\n")
		if i := strings.Index(v, " #"); i >= 0 {
			v = v[:i]
		}
		if strings.HasPrefix(v, "#") {
			v = ""
		}
		it.value, it.to = strings.TrimSpace(v), end
		out, at = append(out, it), end
	}
	return out
}

func quoted(s string) (value string, n int, ok bool) {
	q := s[0]
	var b strings.Builder
	for i := 1; i < len(s); i++ {
		switch {
		case s[i] == q:
			return b.String(), i + 1, true
		case s[i] == '\\' && q == '"' && i+1 < len(s):
			i++
			switch s[i] {
			case 'n':
				b.WriteByte('\n')
			case 'r':
				b.WriteByte('\r')
			case 't':
				b.WriteByte('\t')
			case '"', '\\', '$':
				b.WriteByte(s[i])
			default:
				b.WriteByte('\\')
				b.WriteByte(s[i])
			}
		default:
			b.WriteByte(s[i])
		}
	}
	return "", 0, false
}

// parseDotenv gives each variable once; a later line wins, as in Compose.
func parseDotenv(text string) (vars []wire.EnvVar, at map[string]int) {
	at = map[string]int{}
	vars = []wire.EnvVar{}
	for _, it := range scanDotenv(text) {
		if i, ok := at[it.key]; ok {
			vars[i].Value = it.value
			continue
		}
		at[it.key] = len(vars)
		vars = append(vars, wire.EnvVar{Key: it.key, Value: it.value})
	}
	return
}

var plainValue = regexp.MustCompile(`^[A-Za-z0-9_./:@%+,=?&~^*-]*$`)

// dotenvLine writes a value so that Compose reads back exactly the same.
func dotenvLine(key, value string) string {
	switch {
	case plainValue.MatchString(value):
		return key + "=" + value + "\n"
	case !strings.ContainsAny(value, "'\n\r\\"):
		return key + "='" + value + "'\n"
	}
	return key + `="` + strings.NewReplacer(`\`, `\\`, `"`, `\"`, "$", `\$`, "\n", `\n`, "\r", `\r`).Replace(value) + "\"\n"
}

// editDotenv changes only the lines of the variables it is told about, so
// comments and order stay.
func editDotenv(text string, set []wire.EnvVar, unset []string) string {
	var b strings.Builder
	done := map[string]bool{}
	last := 0
	for _, it := range scanDotenv(text) {
		i := slices.IndexFunc(set, func(v wire.EnvVar) bool { return v.Key == it.key })
		if i < 0 && !slices.Contains(unset, it.key) {
			continue
		}
		b.WriteString(text[last:it.from])
		if i >= 0 && !done[it.key] {
			b.WriteString(dotenvLine(it.key, set[i].Value))
			done[it.key] = true
		}
		last = it.to
	}
	b.WriteString(text[last:])
	out := b.String()
	for _, v := range set {
		if !done[v.Key] {
			if out != "" && !strings.HasSuffix(out, "\n") {
				out += "\n"
			}
			out += dotenvLine(v.Key, v.Value)
			done[v.Key] = true
		}
	}
	return out
}

package message

import (
	"cmp"
	"regexp"
	"slices"
	"strings"
)

// AuthResult is one Authentication-Results field (RFC 8601), or the copy of
// one in an ARC set (RFC 8617).
type AuthResult struct {
	Server      string // lowercase, empty if the field does not name the server
	arc         bool
	dmarcFailed bool
	methods     []method
}

// method is the outcome of one check, such as "dkim=pass header.d=example.com".
type method struct {
	name, result string
	props        map[string]string
}

// Authenticated reports whether one of the trusted servers has confirmed every
// From domain, by DMARC or by a DKIM signature of the domain or its parent.
//
// Results below those of a trusted server come from earlier servers, such as
// an alias service that replaced the original sender, or from the sender. They
// are ignored unless checkForwarded is set, and even then only failures count: a
// sender can add results, but not remove any.
func (i Info) Authenticated(trusted []string, checkForwarded bool) bool {
	var seen, confirmed []string
	for _, r := range i.AuthResults {
		isTrusted := slices.Contains(trusted, r.Server)
		// A server adds its own field above everything it received, so any
		// further one with its name may be forged.
		usable := isTrusted && !r.arc && !slices.Contains(seen, r.Server)
		if r.dmarcFailed && (usable || checkForwarded && (isTrusted || len(seen) > 0)) {
			return false
		}
		if !usable {
			continue
		}
		seen = append(seen, r.Server)
		for _, m := range r.methods {
			switch {
			case m.name == "dmarc" && m.result == "pass":
				confirmed = append(confirmed, domainOf(m.props["header.from"]))
			case m.name == "dkim" && m.result == "pass":
				d := m.props["header.d"]
				if d == "" {
					d = m.props["header.i"] // some servers report only this one
				}
				confirmed = append(confirmed, domainOf(d))
			}
		}
	}
	for _, from := range i.FromDomains {
		if !slices.ContainsFunc(confirmed, func(d string) bool {
			return d != "" && (from == d || strings.HasSuffix(from, "."+d))
		}) {
			return false
		}
	}
	return len(i.FromDomains) > 0
}

// AuthServers returns the names of the servers that added results.
func (i Info) AuthServers() []string {
	return i.servers(func(r AuthResult) bool { return r.Server != "" && !r.arc })
}

// DMARCFailedBy returns the names of the servers that reported dmarc=fail.
func (i Info) DMARCFailedBy() []string {
	return i.servers(func(r AuthResult) bool { return r.dmarcFailed })
}

func (i Info) servers(include func(AuthResult) bool) []string {
	var names []string
	for _, r := range i.AuthResults {
		if name := cmp.Or(r.Server, "unnamed"); include(r) && !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	return names
}

// dmarcFailRE looks at the raw field on purpose. A server may repeat text of
// the sender, such as the envelope address, in a way that makes the results
// after it look like part of a comment.
var dmarcFailRE = regexp.MustCompile(`(?i)\bdmarc(\s*/\s*\d+)?\s*=\s*fail\b`)

func (i *Info) addAuthResult(value string, arc bool) {
	failed := dmarcFailRE.MatchString(value)
	if arc {
		_, value, _ = strings.Cut(value, ";") // number of the ARC set, "i=1"
	}
	r := parseAuthResult(value)
	r.arc, r.dmarcFailed = arc, failed
	i.AuthResults = append(i.AuthResults, r)
}

func parseAuthResult(value string) AuthResult {
	statements, ok := authStatements(value)
	// Some servers leave out their name and start with the first result.
	if len(statements[0]) == 0 || strings.Contains(statements[0][0], "=") {
		return AuthResult{}
	}
	r := AuthResult{Server: strings.ToLower(statements[0][0])}
	if !ok {
		// Still counts as a field of this server, but its results are unusable.
		return r
	}
	for _, tokens := range statements[1:] {
		if len(tokens) == 0 {
			continue
		}
		name, result, _ := strings.Cut(strings.ToLower(tokens[0]), "=")
		name, _, _ = strings.Cut(name, "/") // optional method version
		m := method{name: name, result: result, props: map[string]string{}}
		for _, t := range tokens[1:] {
			k, v, _ := strings.Cut(t, "=")
			if k = strings.ToLower(k); m.props[k] == "" {
				m.props[k] = v
			}
		}
		r.methods = append(r.methods, m)
	}
	return r
}

// authStatements splits a field at semicolons and then at spaces. Comments are
// dropped and quoted text is kept together, because both may hold text chosen
// by the sender. It returns false if a comment or quote is not closed.
func authStatements(value string) ([][]string, bool) {
	statements := [][]string{nil}
	var token strings.Builder
	endToken := func() {
		if token.Len() > 0 {
			last := len(statements) - 1
			statements[last] = append(statements[last], token.String())
			token.Reset()
		}
	}
	depth, quoted := 0, false
	for i := 0; i < len(value); i++ {
		c := value[i]
		escaped := c == '\\' && (quoted || depth > 0) && i+1 < len(value)
		if escaped {
			i++
			c = value[i]
		}
		switch {
		case depth > 0:
			if !escaped && c == '(' {
				depth++
			} else if !escaped && c == ')' {
				depth--
			}
		case quoted:
			if !escaped && c == '"' {
				quoted = false
			} else {
				token.WriteByte(c)
			}
		case c == '"':
			quoted = true
		case c == '(':
			endToken()
			depth++
		case c == ' ' || c == '\t':
			endToken()
		case c == ';':
			endToken()
			statements = append(statements, nil)
		default:
			token.WriteByte(c)
		}
	}
	endToken()
	return statements, depth == 0 && !quoted
}

// domainOf returns the lowercase domain of an address or a plain domain.
func domainOf(s string) string {
	return strings.ToLower(s[strings.LastIndexByte(s, '@')+1:])
}

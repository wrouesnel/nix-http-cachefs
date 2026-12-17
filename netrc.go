package cachefs

import (
	"errors"
	"fmt"
	"strings"
)

// netrcCredentials is a login and password from a netrc file.
type netrcCredentials struct {
	login, password string
}

// netrc holds the credentials of a netrc file: per machine, and the default.
type netrc struct {
	machines   map[string]netrcCredentials // by lowercase host name
	defaultEnt *netrcCredentials
}

// lookup returns the credentials for host: its machine entry, else the default.
func (n *netrc) lookup(host string) (netrcCredentials, bool) {
	if c, ok := n.machines[strings.ToLower(host)]; ok {
		return c, true
	}
	if n.defaultEnt != nil {
		return *n.defaultEnt, true
	}
	return netrcCredentials{}, false
}

var errNetrcSyntax = errors.New("netrc syntax error")

type netrcToken struct {
	text string
	line int
}

// parseNetrc parses netrc content: whitespace-separated tokens, where
// "machine NAME" or "default" starts an entry and "login", "password" and
// "account" take a value. A line whose first non-blank character is "#" is a
// comment. "macdef NAME" starts a macro, which runs to the next blank line.
// Host names match case-insensitively. As in other netrc readers, the first
// entry for a machine wins.
func parseNetrc(content string) (*netrc, error) {
	lines := strings.Split(content, "\n")
	var tokens []netrcToken
	for i, line := range lines {
		if strings.HasPrefix(strings.TrimSpace(line), "#") {
			continue
		}
		for _, f := range strings.Fields(line) {
			tokens = append(tokens, netrcToken{text: f, line: i})
		}
	}

	n := &netrc{machines: map[string]netrcCredentials{}}
	var (
		current   *netrcCredentials
		name      string
		isDefault bool
	)
	finish := func() {
		if current == nil {
			return
		}
		if isDefault {
			if n.defaultEnt == nil {
				n.defaultEnt = current
			}
		} else if _, seen := n.machines[name]; !seen {
			n.machines[name] = *current
		}
		current = nil
	}
	syntaxErr := func(tok netrcToken, msg string) error {
		return fmt.Errorf("%w: line %d: %s", errNetrcSyntax, tok.line+1, msg)
	}

	for i := 0; i < len(tokens); i++ {
		tok := tokens[i]
		switch tok.text {
		case "default":
			finish()
			current, name, isDefault = &netrcCredentials{}, "", true
		case "macdef":
			// Skip the rest of this line and the macro body, which ends at
			// the next blank line.
			end := tok.line + 1
			for end < len(lines) && strings.TrimSpace(lines[end]) != "" {
				end++
			}
			for i+1 < len(tokens) && tokens[i+1].line < end {
				i++
			}
		case "machine", "login", "password", "account":
			if i+1 >= len(tokens) {
				return nil, syntaxErr(tok, tok.text+" has no value")
			}
			i++
			value := tokens[i].text
			switch tok.text {
			case "machine":
				finish()
				current, name, isDefault = &netrcCredentials{}, strings.ToLower(value), false
			case "login":
				if current == nil {
					return nil, syntaxErr(tok, "login outside a machine entry")
				}
				current.login = value
			case "password":
				if current == nil {
					return nil, syntaxErr(tok, "password outside a machine entry")
				}
				current.password = value
			}
		default:
			return nil, syntaxErr(tok, fmt.Sprintf("unexpected token %q", tok.text))
		}
	}
	finish()
	return n, nil
}

package cachefs

import (
	"errors"
	"strconv"
	"strings"
)

// netrcCredentials is a login and password from a netrc file.
type netrcCredentials struct {
	login, password string
}

// netrc holds the credentials of a netrc file: per machine, and the default.
type netrc struct {
	machines   map[string]netrcCredentials
	defaultEnt *netrcCredentials
}

// lookup returns the credentials for host: its machine entry, else the default.
func (n *netrc) lookup(host string) (netrcCredentials, bool) {
	if c, ok := n.machines[host]; ok {
		return c, true
	}
	if n.defaultEnt != nil {
		return *n.defaultEnt, true
	}
	return netrcCredentials{}, false
}

var errNetrcSyntax = errors.New("netrc syntax error")

// parseNetrc parses netrc content: whitespace-separated tokens, where
// "machine NAME" or "default" starts an entry and "login", "password" and
// "account" take a value. "macdef NAME" starts a macro, which runs to the next
// blank line. A "#" at the start of a token starts a comment, which runs to
// the end of the line. As in other netrc readers, the first entry for a
// machine wins.
func parseNetrc(content string) (*netrc, error) {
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

	lines := strings.Split(content, "\n")
	var tokens []string
	for i := 0; i < len(lines); i++ {
		fields := strings.Fields(lines[i])
		for j, f := range fields {
			if strings.HasPrefix(f, "#") {
				fields = fields[:j]
				break
			}
		}
		for j := 0; j < len(fields); j++ {
			if fields[j] == "macdef" {
				// Skip the macro name, the rest of this line and the macro body
				// up to the next blank line.
				tokens = append(tokens, fields[:j]...)
				fields = nil
				for i+1 < len(lines) && strings.TrimSpace(lines[i+1]) != "" {
					i++
				}
				break
			}
		}
		tokens = append(tokens, fields...)
	}

	for i := 0; i < len(tokens); i++ {
		switch tok := tokens[i]; tok {
		case "default":
			finish()
			current, name, isDefault = &netrcCredentials{}, "", true
		case "machine", "login", "password", "account":
			if i+1 >= len(tokens) {
				return nil, errors.Join(errNetrcSyntax, errors.New(tok+" has no value"))
			}
			value := tokens[i+1]
			i++
			switch tok {
			case "machine":
				finish()
				current, name, isDefault = &netrcCredentials{}, value, false
			case "login", "password":
				if current == nil {
					return nil, errors.Join(errNetrcSyntax, errors.New(tok+" outside a machine entry"))
				}
				if tok == "login" {
					current.login = value
				} else {
					current.password = value
				}
			}
		default:
			return nil, errors.Join(errNetrcSyntax, errors.New("unexpected token "+strconv.Quote(tok)))
		}
	}
	finish()
	return n, nil
}

// Package hosting implements Firebase Hosting request routing.
package hosting

import (
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strconv"
	"strings"
)

type Pattern struct {
	Glob  string `json:"glob,omitempty"`
	Regex string `json:"regex,omitempty"`
}

type Rewrite struct {
	Pattern
	Path           string     `json:"path,omitempty"`
	Function       string     `json:"function,omitempty"`
	FunctionRegion string     `json:"functionRegion,omitempty"`
	Run            *RunTarget `json:"run,omitempty"`
}

type RunTarget struct {
	ServiceID string `json:"serviceId"`
	Region    string `json:"region"`
	Tag       string `json:"tag,omitempty"`
}

type Redirect struct {
	Pattern
	Location   string `json:"location"`
	StatusCode int    `json:"statusCode,omitempty"`
}

type Header struct {
	Pattern
	Headers map[string]string `json:"headers"`
}

type Config struct {
	Rewrites      []Rewrite  `json:"rewrites,omitempty"`
	Redirects     []Redirect `json:"redirects,omitempty"`
	Headers       []Header   `json:"headers,omitempty"`
	CleanURLs     bool       `json:"cleanUrls,omitempty"`
	TrailingSlash string     `json:"trailingSlashBehavior,omitempty"`
}

// matchGlob translates Hosting's path globs into anchored RE2 patterns.
func matchGlob(glob string) string {
	var expr strings.Builder
	for i := 0; i < len(glob); i++ {
		if i+1 < len(glob) && glob[i+1] == '(' && strings.ContainsRune("@+?*", rune(glob[i])) {
			if alternatives, end := extglob(glob, i+2); end >= 0 {
				expr.WriteString("(?:" + strings.Join(alternatives, "|") + ")")
				if glob[i] != '@' {
					expr.WriteByte(glob[i])
				}
				i = end
				continue
			}
		}
		switch glob[i] {
		case '*':
			if strings.HasPrefix(glob[i:], "**/") {
				expr.WriteString("(?:.*/)?")
				i += 2
			} else if strings.HasPrefix(glob[i:], "**") {
				expr.WriteString(".*")
				i++
			} else {
				expr.WriteString("[^/]*")
			}
		case '?':
			expr.WriteString("[^/]")
		case '\\':
			if i+1 < len(glob) {
				i++
			}
			expr.WriteString(regexp.QuoteMeta(glob[i : i+1]))
		case ':':
			end := i + 1
			for end < len(glob) && (glob[end] == '_' || glob[end] >= 'a' && glob[end] <= 'z' || glob[end] >= 'A' && glob[end] <= 'Z' || end > i+1 && glob[end] >= '0' && glob[end] <= '9') {
				end++
			}
			if end == i+1 {
				expr.WriteByte(':')
				continue
			}
			expr.WriteString("(?P<" + glob[i+1:end] + ">")
			if end < len(glob) && glob[end] == '*' {
				expr.WriteString(".*)")
				end++
			} else {
				expr.WriteString("[^/]+)")
			}
			i = end - 1
		case '{':
			end := strings.IndexByte(glob[i+1:], '}')
			if end < 0 {
				expr.WriteString("\\{")
				continue
			}
			end += i + 1
			expr.WriteString("(?:")
			for j, alt := range strings.Split(glob[i+1:end], ",") {
				if j > 0 {
					expr.WriteByte('|')
				}
				expr.WriteString(matchGlob(alt))
			}
			expr.WriteByte(')')
			i = end
		case '[':
			end := strings.IndexByte(glob[i+1:], ']')
			if end < 0 {
				expr.WriteString("\\[")
				continue
			}
			end += i + 1
			characters := glob[i+1 : end]
			if strings.HasPrefix(characters, "!") {
				characters = "^" + characters[1:]
			}
			expr.WriteString("[" + characters + "]")
			i = end
		default:
			expr.WriteString(regexp.QuoteMeta(glob[i : i+1]))
		}
	}
	return expr.String()
}

// extglob splits alternatives at the outer group, allowing nested groups.
func extglob(glob string, start int) ([]string, int) {
	depth, begin := 0, start
	var alternatives []string
	for i := start; i < len(glob); i++ {
		switch glob[i] {
		case '\\':
			i++
		case '(':
			depth++
		case ')':
			if depth == 0 {
				return append(alternatives, matchGlob(glob[begin:i])), i
			}
			depth--
		case '|':
			if depth == 0 {
				alternatives = append(alternatives, matchGlob(glob[begin:i]))
				begin = i + 1
			}
		}
	}
	return nil, -1
}

func (p Pattern) match(requestPath string) (map[string]string, bool) {
	expr := p.Regex
	negative := false
	if expr != "" {
		expr = "^(?:" + expr + ")$"
	}
	if expr == "" {
		if p.Glob == "" {
			return nil, false
		}
		glob := p.Glob
		if strings.HasPrefix(glob, "!") {
			negative = true
			glob = glob[1:]
		}
		if !strings.HasPrefix(glob, "/") {
			glob = "/" + glob
		}
		expr = "^" + matchGlob(glob) + "$"
	}
	re, err := regexp.Compile(expr)
	if err != nil {
		return nil, false
	}
	values := re.FindStringSubmatch(requestPath)
	if negative {
		return nil, values == nil
	}
	if values == nil {
		return nil, false
	}
	captures := map[string]string{}
	for i, name := range re.SubexpNames() {
		if i > 0 {
			captures[strconv.Itoa(i)] = values[i]
			if name != "" {
				captures[name] = values[i]
			}
		}
	}
	return captures, true
}

var captureRef = regexp.MustCompile(`:(?:[a-zA-Z_][a-zA-Z_0-9]*\*?|[0-9]+)`)

func (c Config) RedirectFor(requestPath string) (string, int) {
	for _, redirect := range c.Redirects {
		values, ok := redirect.match(requestPath)
		if !ok {
			continue
		}
		location := captureRef.ReplaceAllStringFunc(redirect.Location, func(ref string) string {
			if value, ok := values[strings.TrimSuffix(ref[1:], "*")]; ok {
				segments := strings.Split(value, "/")
				for i, segment := range segments {
					segments[i] = url.PathEscape(segment)
				}
				return strings.Join(segments, "/")
			}
			return ref
		})
		code := redirect.StatusCode
		if code == 0 {
			code = http.StatusMovedPermanently
		}
		return location, code
	}
	return "", 0
}

func (c Config) HeadersFor(requestPath string) http.Header {
	headers := make(http.Header)
	for _, rule := range c.Headers {
		if _, ok := rule.match(requestPath); ok {
			for k, v := range rule.Headers {
				headers.Set(k, v)
			}
		}
	}
	return headers
}

func (c Config) RewriteFor(requestPath string) (Rewrite, bool) {
	for _, rule := range c.Rewrites {
		if _, ok := rule.match(requestPath); ok {
			return rule, true
		}
	}
	return Rewrite{}, false
}

// ResolveFile checks Hosting's static candidates and returns a canonical
// redirect when the requested spelling needs to change.
func (c Config) ResolveFile(requestPath string, files map[string]string) (file, location string) {
	base := strings.TrimSuffix(requestPath, "/")
	if c.CleanURLs && strings.HasSuffix(base, ".html") && files[base] != "" {
		base = strings.TrimSuffix(base, ".html")
		location = base
	}
	dir := base + "/index.html"
	switch {
	case files[requestPath] != "" && location == "":
		file = requestPath
	case base != "" && files[base] != "" && location == "":
		file = base
	case c.CleanURLs && files[base+".html"] != "":
		file = base + ".html"
	case files[dir] != "":
		file = dir
	}
	if file == "" || base == "" {
		return file, location
	}
	switch c.TrailingSlash {
	case "ADD":
		if path.Ext(base) == "" && !strings.HasSuffix(requestPath, "/") {
			location = base + "/"
		}
	case "REMOVE":
		if strings.HasSuffix(requestPath, "/") {
			location = base
		}
	default:
		if file == dir && !strings.HasSuffix(requestPath, "/") {
			location = base + "/"
		} else if file != dir && strings.HasSuffix(requestPath, "/") {
			location = base
		}
	}
	return file, location
}

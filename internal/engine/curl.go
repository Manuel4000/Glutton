package engine

import (
	"encoding/base64"
	"errors"
	"strings"
)

// CurlRequest is what we keep from a pasted "Copy as cURL" command.
type CurlRequest struct {
	URL     string
	Headers map[string]string
	Warning string
}

// LooksLikeCurl reports whether text is a curl command.
func LooksLikeCurl(s string) bool {
	s = strings.TrimSpace(s)
	return strings.HasPrefix(s, "curl ") || strings.HasPrefix(s, "curl.exe ")
}

// ParseCurl understands bash-style (Chrome/Firefox "Copy as cURL"), $'..' quoting,
// and Windows cmd-style (^-escaped) commands.
func ParseCurl(cmd string) (*CurlRequest, error) {
	cmd = strings.TrimSpace(cmd)
	if strings.Contains(cmd, "^\"") || strings.Contains(cmd, "^\n") || strings.Contains(cmd, "^\r\n") {
		cmd = unCmdEscape(cmd)
	}
	args, err := shellSplit(cmd)
	if err != nil {
		return nil, err
	}
	if len(args) == 0 || !(args[0] == "curl" || args[0] == "curl.exe") {
		return nil, errors.New("not a curl command")
	}
	r := &CurlRequest{Headers: map[string]string{}}
	setHeader := func(h string) {
		i := strings.IndexByte(h, ':')
		if i <= 0 {
			return
		}
		k := strings.TrimSpace(h[:i])
		v := strings.TrimSpace(h[i+1:])
		lk := strings.ToLower(k)
		// Headers that would break ranged, uncompressed transfers or are per-request.
		switch lk {
		case "range", "accept-encoding", "content-length", "host", "if-range", "if-none-match", "if-modified-since":
			return
		}
		r.Headers[k] = v
	}
	for i := 1; i < len(args); i++ {
		a := args[i]
		next := func() string {
			if i+1 < len(args) {
				i++
				return args[i]
			}
			return ""
		}
		switch {
		case a == "-H" || a == "--header":
			setHeader(next())
		case a == "-b" || a == "--cookie":
			r.Headers["Cookie"] = next()
		case a == "-A" || a == "--user-agent":
			r.Headers["User-Agent"] = next()
		case a == "-e" || a == "--referer":
			r.Headers["Referer"] = next()
		case a == "-u" || a == "--user":
			r.Headers["Authorization"] = "Basic " + base64.StdEncoding.EncodeToString([]byte(next()))
		case a == "--url":
			r.URL = next()
		case a == "-X" || a == "--request":
			if m := strings.ToUpper(next()); m != "GET" {
				r.Warning = "request method " + m + " ignored; downloads use GET"
			}
		case a == "-d" || strings.HasPrefix(a, "--data") || a == "-F" || a == "--form":
			next()
			r.Warning = "request body ignored; downloads use GET"
		case a == "-o" || a == "--output" || a == "--max-time" || a == "-m" || a == "--connect-timeout" ||
			a == "-x" || a == "--proxy" || a == "-r" || a == "--range" || a == "-w" || a == "--write-out":
			next()
		case strings.HasPrefix(a, "-"):
			// flags without values (--compressed, -L, -s, --insecure, ...)
		default:
			if r.URL == "" {
				r.URL = a
			}
		}
	}
	if r.URL == "" {
		return nil, errors.New("no URL found in curl command")
	}
	return r, nil
}

func unCmdEscape(s string) string {
	s = strings.ReplaceAll(s, "^\r\n", " ")
	s = strings.ReplaceAll(s, "^\n", " ")
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '^' && i+1 < len(s) {
			i++
			b.WriteByte(s[i])
			continue
		}
		b.WriteByte(s[i])
	}
	// cmd uses "..." quoting with \" inside JSON etc; treat like bash double quotes.
	return b.String()
}

func shellSplit(s string) ([]string, error) {
	var args []string
	var cur strings.Builder
	inArg := false
	i := 0
	for i < len(s) {
		c := s[i]
		switch {
		case c == '\\' && i+1 < len(s) && (s[i+1] == '\n' || s[i+1] == '\r'):
			i += 2
			if i < len(s) && s[i] == '\n' {
				i++
			}
		case c == ' ' || c == '\t' || c == '\n' || c == '\r':
			if inArg {
				args = append(args, cur.String())
				cur.Reset()
				inArg = false
			}
			i++
		case c == '$' && i+1 < len(s) && s[i+1] == '\'':
			inArg = true
			i += 2
			for i < len(s) && s[i] != '\'' {
				if s[i] == '\\' && i+1 < len(s) {
					i++
					switch s[i] {
					case 'n':
						cur.WriteByte('\n')
					case 't':
						cur.WriteByte('\t')
					case 'r':
						cur.WriteByte('\r')
					default:
						cur.WriteByte(s[i])
					}
					i++
					continue
				}
				cur.WriteByte(s[i])
				i++
			}
			if i >= len(s) {
				return nil, errors.New("unterminated quote")
			}
			i++
		case c == '\'':
			inArg = true
			i++
			for i < len(s) && s[i] != '\'' {
				cur.WriteByte(s[i])
				i++
			}
			if i >= len(s) {
				return nil, errors.New("unterminated quote")
			}
			i++
		case c == '"':
			inArg = true
			i++
			for i < len(s) && s[i] != '"' {
				if s[i] == '\\' && i+1 < len(s) && strings.ContainsRune("\"\\$`", rune(s[i+1])) {
					i++
				}
				cur.WriteByte(s[i])
				i++
			}
			if i >= len(s) {
				return nil, errors.New("unterminated quote")
			}
			i++
		case c == '\\' && i+1 < len(s):
			inArg = true
			cur.WriteByte(s[i+1])
			i += 2
		default:
			inArg = true
			cur.WriteByte(c)
			i++
		}
	}
	if inArg {
		args = append(args, cur.String())
	}
	return args, nil
}

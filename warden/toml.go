package main

// Minimal TOML-subset parser for warden configs: sections, string /
// int / float / bool scalars, one-dimensional arrays, comments, strict
// syntax. Unknown keys or malformed values are errors — typos in a
// security config must never pass silently.

import (
	"fmt"
	"strconv"
	"strings"
)

type tomlDoc map[string]map[string]tomlVal

type tomlVal struct {
	str   string
	num   float64
	b     bool
	arr   []string
	nums  []float64
	kind  byte // 's' 'n' 'b' 'a' 'A'
}

func parseTOML(src string) (tomlDoc, error) {
	doc := tomlDoc{}
	cur := doc[""] // keys before any section header: error later
	cur = nil
	lines := strings.Split(src, "\n")
	for ln, raw := range lines {
		line := stripComment(raw)
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "[") {
			if !strings.HasSuffix(line, "]") {
				return nil, fmt.Errorf("line %d: bad section header", ln+1)
			}
			name := strings.TrimSpace(line[1 : len(line)-1])
			if name == "" || strings.ContainsAny(name, " []") {
				return nil, fmt.Errorf("line %d: bad section name %q", ln+1, name)
			}
			if _, ok := doc[name]; ok {
				return nil, fmt.Errorf("line %d: duplicate section %q", ln+1, name)
			}
			doc[name] = map[string]tomlVal{}
			cur = doc[name]
			continue
		}
		eq := strings.Index(line, "=")
		if eq <= 0 {
			return nil, fmt.Errorf("line %d: expected key = value", ln+1)
		}
		if cur == nil {
			return nil, fmt.Errorf("line %d: key outside any section", ln+1)
		}
		key := strings.TrimSpace(line[:eq])
		valStr := strings.TrimSpace(line[eq+1:])
		v, err := parseVal(valStr)
		if err != nil {
			return nil, fmt.Errorf("line %d: %w", ln+1, err)
		}
		if _, dup := cur[key]; dup {
			return nil, fmt.Errorf("line %d: duplicate key %q", ln+1, key)
		}
		cur[key] = v
	}
	return doc, nil
}

func stripComment(s string) string {
	inStr := false
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '"':
			inStr = !inStr
		case '#':
			if !inStr {
				return s[:i]
			}
		}
	}
	return s
}

func parseVal(s string) (tomlVal, error) {
	switch {
	case s == "true":
		return tomlVal{b: true, kind: 'b'}, nil
	case s == "false":
		return tomlVal{b: false, kind: 'b'}, nil
	case strings.HasPrefix(s, "\"") && strings.HasSuffix(s, "\"") && len(s) >= 2:
		unq, err := unquote(s)
		if err != nil {
			return tomlVal{}, err
		}
		return tomlVal{str: unq, kind: 's'}, nil
	case strings.HasPrefix(s, "["):
		if !strings.HasSuffix(s, "]") {
			return tomlVal{}, fmt.Errorf("bad array %q", s)
		}
		inner := strings.TrimSpace(s[1 : len(s)-1])
		if inner == "" {
			return tomlVal{arr: nil, kind: 'a'}, nil
		}
		parts := splitTopLevel(inner)
		if len(parts) == 0 {
			return tomlVal{}, fmt.Errorf("bad array %q", s)
		}
		if strings.HasPrefix(parts[0], "\"") {
			out := []string{}
			for _, p := range parts {
				if !strings.HasPrefix(p, "\"") || !strings.HasSuffix(p, "\"") {
					return tomlVal{}, fmt.Errorf("bad array element %q", p)
				}
				u, err := unquote(p)
				if err != nil {
					return tomlVal{}, err
				}
				out = append(out, u)
			}
			return tomlVal{arr: out, kind: 'a'}, nil
		}
		nums := []float64{}
		for _, p := range parts {
			n, err := strconv.ParseFloat(strings.TrimSpace(p), 64)
			if err != nil {
				return tomlVal{}, fmt.Errorf("bad array element %q: %v", p, err)
			}
			nums = append(nums, n)
		}
		return tomlVal{nums: nums, kind: 'A'}, nil
	default:
		if strings.HasPrefix(s, "\"") {
			return tomlVal{}, fmt.Errorf("unterminated string %q", s)
		}
		n, err := strconv.ParseFloat(s, 64)
		if err != nil {
			return tomlVal{}, fmt.Errorf("bad value %q", s)
		}
		return tomlVal{num: n, kind: 'n'}, nil
	}
}

func splitTopLevel(s string) []string {
	var parts []string
	depth := 0
	inStr := false
	start := 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '"':
			inStr = !inStr
		case '[':
			if !inStr {
				depth++
			}
		case ']':
			if !inStr {
				depth--
			}
		case ',':
			if !inStr && depth == 0 {
				parts = append(parts, strings.TrimSpace(s[start:i]))
				start = i + 1
			}
		}
	}
	last := strings.TrimSpace(s[start:])
	if last != "" {
		parts = append(parts, last)
	}
	return parts
}

func unquote(s string) (string, error) {
	if len(s) < 2 {
		return "", fmt.Errorf("bad string")
	}
	body := s[1 : len(s)-1]
	var b strings.Builder
	for i := 0; i < len(body); i++ {
		if body[i] != '\\' {
			b.WriteByte(body[i])
			continue
		}
		if i+1 >= len(body) {
			return "", fmt.Errorf("dangling escape in string %q", s)
		}
		i++
		switch body[i] {
		case 'n':
			b.WriteByte('\n')
		case 't':
			b.WriteByte('\t')
		case 'r':
			b.WriteByte('\r')
		case '\\':
			b.WriteByte('\\')
		case '"':
			b.WriteByte('"')
		default:
			return "", fmt.Errorf("unsupported escape \\%c in string", body[i])
		}
	}
	return b.String(), nil
}

// ---- typed accessors with unknown-key detection ----

type section struct {
	name string
	vals map[string]tomlVal
}

func (d tomlDoc) section(name string) (*section, error) {
	m, ok := d[name]
	if !ok {
		return nil, fmt.Errorf("missing section [%s]", name)
	}
	return &section{name: name, vals: m}, nil
}

func (s *section) done() error { return nil } // placeholder for future cross-checks

func (s *section) str(key string, def string) (string, error) {
	v, ok := s.vals[key]
	if !ok {
		return def, nil
	}
	if v.kind != 's' {
		return "", fmt.Errorf("[%s] %s: want string", s.name, key)
	}
	return v.str, nil
}

func (s *section) num(key string, def float64) (float64, error) {
	v, ok := s.vals[key]
	if !ok {
		return def, nil
	}
	if v.kind != 'n' {
		return 0, fmt.Errorf("[%s] %s: want number", s.name, key)
	}
	return v.num, nil
}

func (s *section) boolean(key string, def bool) (bool, error) {
	v, ok := s.vals[key]
	if !ok {
		return def, nil
	}
	if v.kind != 'b' {
		return false, fmt.Errorf("[%s] %s: want bool", s.name, key)
	}
	return v.b, nil
}

func (s *section) numArr(key string, def []float64) ([]float64, error) {
	v, ok := s.vals[key]
	if !ok {
		return def, nil
	}
	if v.kind != 'A' {
		return nil, fmt.Errorf("[%s] %s: want number array", s.name, key)
	}
	return v.nums, nil
}

func (s *section) strArr(key string, def []string) ([]string, error) {
	v, ok := s.vals[key]
	if !ok {
		return def, nil
	}
	if v.kind != 'a' {
		return nil, fmt.Errorf("[%s] %s: want string array", s.name, key)
	}
	return v.arr, nil
}

// unknown returns the keys present but not consumed (call after all
// accessor calls to enforce strictness).
func (s *section) unknown(known map[string]bool) []string {
	var out []string
	for k := range s.vals {
		if !known[k] {
			out = append(out, k)
		}
	}
	return out
}

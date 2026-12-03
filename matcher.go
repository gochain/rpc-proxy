package main

import (
	"regexp"
	"strings"
)

type matcher struct {
	exact    map[string]struct{}
	patterns []*regexp.Regexp
}

func (m matcher) MatchAnyRule(method string) bool {
	if method == "" {
		return false
	}
	if _, ok := m.exact[method]; ok {
		return true
	}
	for _, re := range m.patterns {
		if re.MatchString(method) {
			return true
		}
	}
	return false
}

func isPlainMethodName(rule string) bool {
	if rule == "" {
		return false
	}
	for i := 0; i < len(rule); i++ {
		c := rule[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '-') {
			return false
		}
	}
	return true
}

func newMatcher(rules []string) (matcher, error) {
	m := matcher{
		exact: make(map[string]struct{}, len(rules)),
	}
	for _, p := range rules {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if isPlainMethodName(p) {
			m.exact[p] = struct{}{}
			continue
		}
		compiled, err := regexp.Compile(p)
		if err != nil {
			return matcher{}, err
		}
		m.patterns = append(m.patterns, compiled)
	}
	return m, nil
}

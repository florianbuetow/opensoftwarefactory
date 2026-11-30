package main

import (
	"fmt"
	"strings"
)

type policyToken struct {
	id         string
	start, end int
}

func (r *registry) parsePolicyTokens(text string) ([]policyToken, error) {
	const open = "{{policy::"
	var tokens []policyToken
	for offset := 0; ; {
		relative := strings.Index(text[offset:], open)
		if relative < 0 {
			return tokens, nil
		}
		start := offset + relative
		closeRelative := strings.Index(text[start+len(open):], "}}")
		if closeRelative < 0 {
			return nil, fmt.Errorf("systemprompt.md has malformed policy reference")
		}
		end := start + len(open) + closeRelative + 2
		id := text[start+len(open) : end-2]
		if !r.validName(id) {
			return nil, fmt.Errorf("systemprompt.md has malformed policy reference %q", text[start:end])
		}
		tokens = append(tokens, policyToken{start: start, end: end, id: id})
		offset = end
	}
}

package tools

import (
	"sort"
	"strings"
	"unicode"
)

// Search returns visible names and whether one match is specific enough
// to load. A nil allowlist permits all tools in this frozen catalog.
func (lease *Lease) Search(name, query string, allowed map[string]bool) ([]string, bool) {
	keywords := toolSearchWords(query)
	type candidate struct {
		name            string
		coverage, score int
	}
	var matches []candidate
	exact := false
	for _, n := range lease.Names() {
		if allowed != nil && !allowed[n] {
			continue
		}
		if strings.EqualFold(n, name) || strings.EqualFold(n, query) {
			matches = []candidate{{name: n}}
			exact = true
			break
		}
		if name != "" {
			continue
		}
		definition := lease.definitions[n]
		if definition.ValidationError() != nil {
			continue
		}
		coverage, score := scoreToolSearch(definition, keywords)
		if score > 0 {
			matches = append(matches, candidate{n, coverage, score})
		}
	}
	if len(matches) == 0 {
		return nil, false
	}
	sort.SliceStable(matches, func(i, j int) bool {
		if matches[i].coverage != matches[j].coverage {
			return matches[i].coverage > matches[j].coverage
		}
		return matches[i].score > matches[j].score
	})
	load := exact || matches[0].coverage == len(keywords) && (len(matches) == 1 || matches[1].coverage < len(keywords))
	if load {
		matches = matches[:1]
	} else {
		matches = matches[:min(5, len(matches))]
	}

	names := make([]string, len(matches))
	for i, m := range matches {
		names[i] = m.name
	}
	return names, load
}

func toolSearchWords(s string) map[string]bool {
	words := make(map[string]bool)
	for _, word := range strings.FieldsFunc(strings.ToLower(s), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) }) {
		switch word {
		case "a", "an", "the", "to", "for", "of", "and", "with", "in", "by":
		default:
			words[word] = true
		}
	}
	return words
}

// Require evidence in the name, primary purpose or input fields. Mentions in
// usage notes (e.g. Read explains Bash paths) are supporting evidence only.
func scoreToolSearch(def Definition, query map[string]bool) (coverage, score int) {
	name := toolSearchWords(def.Name)
	purpose, _, _ := strings.Cut(def.Description, ".")
	primary := toolSearchWords(purpose)
	props, _ := def.Parameters["properties"].(map[string]any)
	for key := range props {
		if key != "requested_capabilities" {
			for word := range toolSearchWords(key) {
				primary[word] = true
			}
		}
	}
	description := toolSearchWords(def.Description)
	anchor := false
	for word := range query {
		switch {
		case name[word]:
			anchor = true
			score += 5
		case primary[word]:
			anchor = true
			score += 3
		case description[word]:
			score++
		default:
			continue
		}
		coverage++
	}
	if !anchor || coverage*2 < len(query) {
		return 0, 0
	}
	return coverage, score
}

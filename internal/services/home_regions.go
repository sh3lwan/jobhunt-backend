package services

import (
	"log"
	"regexp"
	"strings"
)

// defaultHomeRegions is used when CANDIDATE_HOME_REGIONS is unset.
const defaultHomeRegions = "egypt,brazil"

// homeRegion describes one place the candidate can work without visa
// sponsorship. Mirrors HOME_REGIONS in jobscrapper/src/geoDetector.ts — keep
// the two registries in sync.
type homeRegion struct {
	// labels are country-specific geo_restriction values local to the region.
	labels []string
	// tokens make a multi-country / region-wide ("in-country") posting local
	// when its location or detected phrase names one of them.
	tokens []string
}

var homeRegionRegistry = map[string]homeRegion{
	"egypt": {tokens: []string{`egypt`, `cairo`}},
	// Brazil also covers the region-wide scopes a Brazil-based candidate
	// satisfies: LATAM / Americas postings, i.e. Americas time zones.
	"brazil": {
		labels: []string{"brazil-only"},
		tokens: []string{`bra[sz]il`, `latam`, `latin\s+america`, `south\s+america`, `americas`, `amer`},
	},
}

// homePolicy is the resolved set of regions where a restricted posting is
// eligible for the candidate instead of blocked.
type homePolicy struct {
	regions []string
	labels  map[string]bool
	localRe *regexp.Regexp // nil when no region is configured
}

// newHomePolicy builds the policy from a CANDIDATE_HOME_REGIONS value:
// comma-separated registry keys, empty = defaultHomeRegions, "none" = no
// home exemptions at all.
func newHomePolicy(raw string) homePolicy {
	raw = strings.ToLower(strings.TrimSpace(raw))
	if raw == "" {
		raw = defaultHomeRegions
	}

	policy := homePolicy{labels: map[string]bool{}}
	if raw == "none" {
		return policy
	}

	var tokens []string
	seen := map[string]bool{}

	for _, key := range strings.Split(raw, ",") {
		key = strings.TrimSpace(key)
		if key == "" || seen[key] {
			continue
		}

		region, ok := homeRegionRegistry[key]
		if !ok {
			log.Printf("Unknown CANDIDATE_HOME_REGIONS entry %q ignored", key)
			continue
		}

		seen[key] = true
		policy.regions = append(policy.regions, key)
		for _, label := range region.labels {
			policy.labels[label] = true
		}
		tokens = append(tokens, region.tokens...)
	}

	if len(tokens) > 0 {
		policy.localRe = regexp.MustCompile(`(?i)\b(?:` + strings.Join(tokens, "|") + `)\b`)
	}

	return policy
}

// isLocal reports whether a restricted posting is scoped to one of the
// candidate's home regions: its label is a home country, or it is a
// multi-country / region-wide posting whose location (or the phrase the
// restriction was detected from) names a home region.
func (p homePolicy) isLocal(restriction, location, detail string) bool {
	if restriction == "" {
		return false
	}
	if p.labels[restriction] {
		return true
	}
	if restriction != "in-country" || p.localRe == nil {
		return false
	}
	return p.localRe.MatchString(location) || p.localRe.MatchString(detail)
}

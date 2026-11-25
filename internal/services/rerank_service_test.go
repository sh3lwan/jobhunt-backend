package services

import (
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/sh3lwan/jobhunter/internal/repository"
)

const testConstraints = "Based in Cairo, Egypt; needs sponsorship for country-restricted roles"

func rerankMatch(restriction string, sponsorship *bool, location string, detail string) repository.GetMatchesNeedingRerankRow {
	m := repository.GetMatchesNeedingRerankRow{
		GeoRestriction: pgtype.Text{String: restriction, Valid: restriction != ""},
		Location:       pgtype.Text{String: location, Valid: location != ""},
		GeoDetail:      pgtype.Text{String: detail, Valid: detail != ""},
	}
	if sponsorship != nil {
		m.GeoSponsorship = pgtype.Bool{Bool: *sponsorship, Valid: true}
	}
	return m
}

func TestGeoIneligibility(t *testing.T) {
	yes, no := true, false

	tests := []struct {
		name     string
		home     string // CANDIDATE_HOME_REGIONS; "" = default (egypt,brazil)
		match    repository.GetMatchesNeedingRerankRow
		blocked  bool
		capScore int
	}{
		{"open scope stays eligible", "", rerankMatch("", nil, "Remote", ""), false, 0},
		{"sponsorship offered stays eligible", "", rerankMatch("us-only", &yes, "San Francisco", ""), false, 0},
		{"restriction with sponsorship refused caps at 25", "", rerankMatch("us-only", &no, "New York", ""), true, 25},
		{"restriction with sponsorship unstated caps at 45", "", rerankMatch("eu-only", nil, "Berlin", ""), true, 45},
		{"in-country local to candidate stays eligible", "", rerankMatch("in-country", nil, "Cairo, Egypt", ""), false, 0},
		{"in-country elsewhere caps at 45", "", rerankMatch("in-country", nil, "Mexico City, Mexico", ""), true, 45},

		{"brazil-only stays eligible", "", rerankMatch("brazil-only", nil, "Florianópolis, Santa Catarina, Brazil", ""), false, 0},
		{"brazil-only refusing sponsorship stays eligible", "", rerankMatch("brazil-only", &no, "São Paulo", ""), false, 0},
		{"multi-country posting naming Brazil stays eligible", "", rerankMatch("in-country", nil, "US / Brasil", ""), false, 0},
		{"Americas-wide posting stays eligible", "", rerankMatch("in-country", nil, "Remote, AMER", ""), false, 0},
		{"LATAM posting stays eligible", "", rerankMatch("in-country", nil, "Remote - LATAM", ""), false, 0},
		{"home region named only in the detected phrase stays eligible", "", rerankMatch("in-country", nil, "Remote", "Remote - Brazil; Remote - US"), false, 0},
		{"North America posting still caps", "", rerankMatch("in-country", nil, "North America", ""), true, 45},
		{"US posting with AMER tag still caps", "", rerankMatch("us-only", nil, "Denver, Colorado, United States, AMER", ""), true, 45},

		{"egypt-only home caps Brazil again", "egypt", rerankMatch("brazil-only", nil, "São Paulo, Brazil", ""), true, 45},
		{"brazil-only home caps Egypt", "brazil", rerankMatch("in-country", nil, "Cairo, Egypt", ""), true, 45},
		{"brazil-only home keeps Brazil", " Brazil ", rerankMatch("brazil-only", nil, "Curitiba", ""), false, 0},
		{"no home regions caps every restriction", "none", rerankMatch("in-country", nil, "Cairo, Egypt", ""), true, 45},
		{"unknown region keys are ignored", "atlantis,egypt", rerankMatch("in-country", nil, "Cairo, Egypt", ""), false, 0},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			svc := &RerankService{constraints: testConstraints, home: newHomePolicy(tt.home)}

			capScore, note, blocked := svc.geoIneligibility(tt.match)
			if blocked != tt.blocked {
				t.Fatalf("blocked = %v, want %v", blocked, tt.blocked)
			}
			if capScore != tt.capScore {
				t.Fatalf("capScore = %d, want %d", capScore, tt.capScore)
			}
			if blocked && note == "" {
				t.Fatal("blocked match must carry a gap note")
			}
		})
	}

	unconstrained := &RerankService{home: newHomePolicy("")}
	if _, _, blocked := unconstrained.geoIneligibility(rerankMatch("us-only", &no, "New York", "")); blocked {
		t.Fatal("gate must be inactive when no candidate constraints are configured")
	}
}

// The parser prompt sends any labelled restriction without sponsorship down
// its BLOCKED branch, so home-region postings must reach it unlabelled.
func TestRerankGeoContext(t *testing.T) {
	svc := &RerankService{constraints: testConstraints, home: newHomePolicy("")}

	restriction, constraints := svc.rerankGeoContext(rerankMatch("brazil-only", nil, "Florianópolis, Brazil", ""))
	if restriction != "" {
		t.Fatalf("home-region restriction = %q, want it cleared", restriction)
	}
	if !strings.HasPrefix(constraints, testConstraints) {
		t.Fatalf("constraints must keep the configured text, got %q", constraints)
	}
	for _, want := range []string{"ELIGIBILITY NOTE", "brazil-only", "egypt, brazil"} {
		if !strings.Contains(constraints, want) {
			t.Fatalf("constraints missing %q: %q", want, constraints)
		}
	}

	restriction, constraints = svc.rerankGeoContext(rerankMatch("us-only", nil, "Remote - US", ""))
	if restriction != "us-only" || constraints != testConstraints {
		t.Fatalf("foreign restriction must pass through untouched, got (%q, %q)", restriction, constraints)
	}

	restriction, constraints = svc.rerankGeoContext(rerankMatch("", nil, "Remote", ""))
	if restriction != "" || constraints != testConstraints {
		t.Fatalf("open scope must pass through untouched, got (%q, %q)", restriction, constraints)
	}
}

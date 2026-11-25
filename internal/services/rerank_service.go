package services

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/sh3lwan/jobhunter/internal/repository"
)

// RerankService sends the strongest un-reranked matches to the parser's LLM
// rerank endpoint and stores the recruiter-rubric assessment. Scores from the
// reranker take precedence over the embedding percentage in listings.
type RerankService struct {
	queries     *repository.Queries
	parserURL   string
	constraints string
	home        homePolicy
	client      *http.Client
}

type rerankAssessment struct {
	FitScore     int      `json:"fit_score"`
	SeniorityFit string   `json:"seniority_fit"`
	Strengths    []string `json:"strengths"`
	Gaps         []string `json:"gaps"`
	Explanation  string   `json:"explanation"`
}

// NewRerankService wires the reranker. homeRegions is the raw
// CANDIDATE_HOME_REGIONS value (see newHomePolicy).
func NewRerankService(queries *repository.Queries, parserURL string, candidateConstraints string, homeRegions string) *RerankService {
	return &RerankService{
		queries:     queries,
		parserURL:   parserURL,
		constraints: candidateConstraints,
		home:        newHomePolicy(homeRegions),
		// One LLM call per request; local inference can take tens of seconds,
		// and the first call after idle also pays model-load time.
		client: &http.Client{Timeout: 300 * time.Second},
	}
}

// RerankPending scores up to limit stale top matches, one LLM call each.
// Returns the number successfully reranked.
func (s *RerankService) RerankPending(ctx context.Context, limit int32) (int, error) {
	matches, err := s.queries.GetMatchesNeedingRerank(ctx, limit)

	if err != nil {
		return 0, fmt.Errorf("failed to list matches needing rerank: %w", err)
	}

	done := 0

	for _, match := range matches {
		if ctx.Err() != nil {
			return done, ctx.Err()
		}

		var assessment *rerankAssessment

		if capScore, note, blocked := s.geoIneligibility(match); blocked {
			// The eligibility gate fully determines the score, and local
			// inference is the pipeline's bottleneck — skip the LLM entirely.
			assessment = &rerankAssessment{
				FitScore:     capScore,
				SeniorityFit: "not_assessed",
				Gaps:         []string{note},
				Explanation:  "Deterministic geo-eligibility cap; LLM rerank skipped.",
			}
		} else {
			assessment, err = s.rerankOne(ctx, match)

			if err != nil {
				// Stop the whole batch on a request failure: a timeout means the
				// parser/LLM is struggling, and firing more requests at it only
				// piles up zombie generations. The next tick retries.
				log.Printf("Rerank failed for cv %d job %d (stopping batch): %v", match.CvID, match.JobID, err)
				return done, nil
			}
		}

		details, err := json.Marshal(map[string]any{
			"seniority_fit": assessment.SeniorityFit,
			"strengths":     assessment.Strengths,
			"gaps":          assessment.Gaps,
			"explanation":   assessment.Explanation,
		})

		if err != nil {
			log.Printf("Failed to marshal rerank details for cv %d job %d: %v", match.CvID, match.JobID, err)
			continue
		}

		var score pgtype.Numeric
		if err := score.Scan(fmt.Sprintf("%d", assessment.FitScore)); err != nil {
			log.Printf("Invalid rerank score for cv %d job %d: %v", match.CvID, match.JobID, err)
			continue
		}

		if err := s.queries.UpdateMatchRerank(ctx, repository.UpdateMatchRerankParams{
			CvID:          match.CvID,
			JobID:         match.JobID,
			RerankScore:   score,
			RerankDetails: details,
		}); err != nil {
			log.Printf("Failed to store rerank for cv %d job %d: %v", match.CvID, match.JobID, err)
			continue
		}

		done++
	}

	return done, nil
}

// isHomeScoped reports whether the posting's restriction is scoped to one of
// the candidate's home regions (CANDIDATE_HOME_REGIONS): they need no visa
// there, so it stays eligible.
func (s *RerankService) isHomeScoped(match repository.GetMatchesNeedingRerankRow) bool {
	return s.home.isLocal(match.GeoRestriction.String, match.Location.String, match.GeoDetail.String)
}

// geoIneligibility enforces the eligibility gate deterministically from the
// scrape-time geo flags, instead of trusting the local LLM to apply its
// prompt's cap. Active only when candidate constraints are configured (i.e.
// the candidate has told us restricted postings are a problem for them):
//   - restriction detected + sponsorship explicitly refused -> cap 25
//   - restriction detected + sponsorship not mentioned      -> cap 45
//   - sponsorship offered, open scope, or home-region scope -> eligible
func (s *RerankService) geoIneligibility(match repository.GetMatchesNeedingRerankRow) (capScore int, note string, blocked bool) {
	if s.constraints == "" || !match.GeoRestriction.Valid || match.GeoRestriction.String == "" {
		return 0, "", false
	}
	if match.GeoSponsorship.Valid && match.GeoSponsorship.Bool {
		return 0, "", false
	}
	if s.isHomeScoped(match) {
		return 0, "", false
	}

	capScore, note = 45, "location-restricted posting ("+match.GeoRestriction.String+"), sponsorship not mentioned — verify eligibility"
	if match.GeoSponsorship.Valid && !match.GeoSponsorship.Bool {
		capScore, note = 25, "location-restricted posting ("+match.GeoRestriction.String+") that explicitly refuses visa sponsorship"
	}
	return capScore, note, true
}

// rerankGeoContext returns the restriction label and candidate constraints to
// send to the parser. The rerank prompt routes any detected restriction
// without sponsorship into its BLOCKED branch (score <= 25), so a posting
// scoped to a home region must not carry its raw label: the label is cleared
// and the constraints say why the location is fine.
func (s *RerankService) rerankGeoContext(match repository.GetMatchesNeedingRerankRow) (restriction string, constraints string) {
	restriction, constraints = match.GeoRestriction.String, s.constraints

	if !s.isHomeScoped(match) {
		return restriction, constraints
	}

	note := fmt.Sprintf(
		"ELIGIBILITY NOTE: this posting's location scope (%s) is within the candidate's declared home regions (%s), so it is location-eligible. Do not apply the BLOCKED branch for location; judge any remaining location details (on-site city, time-zone overlap) from the posting text.",
		restriction, strings.Join(s.home.regions, ", "),
	)

	return "", strings.TrimSpace(constraints + "\n" + note)
}

func (s *RerankService) rerankOne(ctx context.Context, match repository.GetMatchesNeedingRerankRow) (*rerankAssessment, error) {
	geoSponsorship := "not stated"
	if match.GeoSponsorship.Valid {
		if match.GeoSponsorship.Bool {
			geoSponsorship = "offered"
		} else {
			geoSponsorship = "refused"
		}
	}

	geoRestriction, constraints := s.rerankGeoContext(match)

	payload, err := json.Marshal(map[string]any{
		"cv_canonical":          match.CvCanonical.String,
		"cv_skills":             match.CvSkills.String,
		"candidate_constraints": constraints,
		"geo_restriction":       geoRestriction,
		"geo_sponsorship":       geoSponsorship,
		"job": map[string]any{
			"title":       match.Title.String,
			"company":     match.Company.String,
			"location":    match.Location.String,
			"tags":        match.Tags,
			"description": match.Description.String,
		},
	})

	if err != nil {
		return nil, fmt.Errorf("failed to marshal rerank payload: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.parserURL+"/api/v1/rerank", bytes.NewReader(payload))

	if err != nil {
		return nil, fmt.Errorf("failed to build rerank request: %w", err)
	}

	req.Header.Set("Content-Type", "application/json")

	resp, err := s.client.Do(req)

	if err != nil {
		return nil, fmt.Errorf("rerank request failed: %w", err)
	}

	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("rerank endpoint returned status %d", resp.StatusCode)
	}

	var assessment rerankAssessment

	if err := json.NewDecoder(resp.Body).Decode(&assessment); err != nil {
		return nil, fmt.Errorf("failed to decode rerank response: %w", err)
	}

	return &assessment, nil
}

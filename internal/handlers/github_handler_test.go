package handlers

import (
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/sh3lwan/jobhunter/internal/repository"
)

func text(s string) pgtype.Text { return pgtype.Text{String: s, Valid: true} }

func TestConnectionViewShowsCodeOnlyWhilePending(t *testing.T) {
	expires := time.Date(2030, 1, 1, 0, 15, 0, 0, time.UTC)
	row := repository.GetGithubConnectionRow{
		Status:          "pending",
		UserCode:        text("WDJB-MJHT"),
		VerificationUri: text("https://github.com/login/device"),
		CodeExpiresAt:   pgtype.Timestamptz{Time: expires, Valid: true},
		ReposStatus:     "idle",
		SyncStatus:      "idle",
	}

	pending := connectionView(row)
	if pending["user_code"] != "WDJB-MJHT" || pending["verification_uri"] != "https://github.com/login/device" {
		t.Fatalf("pending view should carry the code and where to type it, got %v", pending)
	}

	row.Status = "connected"
	row.GithubLogin = text("octocat")
	row.Scopes = text("read:org")
	connected := connectionView(row)
	if _, ok := connected["user_code"]; ok {
		t.Fatalf("a used code must not be returned once connected, got %v", connected)
	}
	if connected["github_login"] != "octocat" || connected["scopes"] != "read:org" {
		t.Fatalf("connected view should carry the login and scopes, got %v", connected)
	}
}

func TestConnectionViewNeverCarriesSecrets(t *testing.T) {
	view := connectionView(repository.GetGithubConnectionRow{Status: "connected", GithubLogin: text("octocat"), ReposStatus: "done", SyncStatus: "failed", SyncError: text("rate limited")})
	for _, key := range []string{"token", "token_encrypted", "device_code", "device_code_encrypted"} {
		if _, ok := view[key]; ok {
			t.Fatalf("connection view must not contain %q", key)
		}
	}
	if view["sync_error"] != "rate limited" {
		t.Fatalf("sync error should be shown, got %v", view["sync_error"])
	}
	if _, ok := view["error"]; ok {
		t.Fatalf("empty errors should be left out, got %v", view)
	}
}

func TestBragScopes(t *testing.T) {
	available := []repository.ListBragScopesRow{
		{Scope: "acme-corp", ScopeKind: "org"},
		{Scope: "octocat/side-project", ScopeKind: "repo"},
	}

	if got := bragScopes(available, nil); len(got) != 2 {
		t.Fatalf("no scopes asked for means all of them, got %v", got)
	}

	got := bragScopes(available, []string{" Acme-Corp ", "someone-else/private"})
	if len(got) != 1 || got[0].Scope != "acme-corp" {
		t.Fatalf("only scopes with selected repositories may be queued, got %v", got)
	}

	if got := bragScopes(available, []string{"not-selected"}); len(got) != 0 {
		t.Fatalf("an unknown scope must queue nothing, got %v", got)
	}
}

func TestParseBragUpdate(t *testing.T) {
	both, err := parseBragUpdate(strings.NewReader(`{"cv_company":"  Acme Inc  ","use_as_project":false}`))
	if err != nil {
		t.Fatalf("both fields: unexpected error %v", err)
	}
	if both.CvCompany == nil || *both.CvCompany != "Acme Inc" {
		t.Errorf("cv_company should be trimmed, got %v", both.CvCompany)
	}
	if both.UseAsProject == nil || *both.UseAsProject {
		t.Errorf("use_as_project should be false, got %v", both.UseAsProject)
	}

	onlySwitch, err := parseBragUpdate(strings.NewReader(`{"use_as_project":true}`))
	if err != nil || onlySwitch.CvCompany != nil || onlySwitch.UseAsProject == nil || !*onlySwitch.UseAsProject {
		t.Errorf("only the switch: got %+v, err %v", onlySwitch, err)
	}

	cleared, err := parseBragUpdate(strings.NewReader(`{"cv_company":""}`))
	if err != nil || cleared.CvCompany == nil || *cleared.CvCompany != "" || cleared.UseAsProject != nil {
		t.Errorf("an empty cv_company clears the name and leaves the switch alone: got %+v, err %v", cleared, err)
	}

	for _, body := range []string{`{}`, `{"other":1}`, `not json`, ``} {
		if _, err := parseBragUpdate(strings.NewReader(body)); err == nil {
			t.Errorf("body %q should be refused", body)
		}
	}
}

package handlers

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/sh3lwan/jobhunter/internal/repository"
	"github.com/sh3lwan/jobhunter/pkg/utils"
)

// GitHub brag documents. The jobbridge worker does every GitHub and model
// call; these handlers only read and write the rows it works from. A row set
// to "requested" is the worker's queue. The stored token never leaves the
// database through this API.

func textOrEmpty(t pgtype.Text) string {
	if t.Valid {
		return t.String
	}
	return ""
}

func timeOrNil(t pgtype.Timestamptz) *time.Time {
	if t.Valid {
		return &t.Time
	}
	return nil
}

func rawJSONOrNil(b []byte) any {
	if len(b) == 0 {
		return nil
	}
	return json.RawMessage(b)
}

// githubUserID returns the signed-in user's id, or writes a 401 and returns false.
func githubUserID(w http.ResponseWriter, r *http.Request) (int64, bool) {
	user, err := utils.GetUserFromContext(r.Context())
	if err != nil {
		utils.RespondJSON(w, http.StatusUnauthorized, map[string]string{"error": "Unauthorized"})
		return 0, false
	}
	return user.ID, true
}

// connectionView is what the dashboard needs to show the GitHub login state.
func connectionView(c repository.GetGithubConnectionRow) map[string]any {
	view := map[string]any{
		"status":          c.Status,
		"include_private": c.IncludePrivate,
		"repos_status":    c.ReposStatus,
		"sync_status":     c.SyncStatus,
		"requested_at":    timeOrNil(c.RequestedAt),
	}
	// The one-time code is only meaningful while GitHub is waiting for it.
	if c.Status == "pending" {
		view["user_code"] = textOrEmpty(c.UserCode)
		view["verification_uri"] = textOrEmpty(c.VerificationUri)
		view["code_expires_at"] = timeOrNil(c.CodeExpiresAt)
	}
	if login := textOrEmpty(c.GithubLogin); login != "" {
		view["github_login"] = login
		view["scopes"] = textOrEmpty(c.Scopes)
		view["connected_at"] = timeOrNil(c.ConnectedAt)
	}
	for key, value := range map[string]string{
		"error":       textOrEmpty(c.Error),
		"repos_error": textOrEmpty(c.ReposError),
		"sync_error":  textOrEmpty(c.SyncError),
	} {
		if value != "" {
			view[key] = value
		}
	}
	if t := timeOrNil(c.ReposListedAt); t != nil {
		view["repos_listed_at"] = t
	}
	if t := timeOrNil(c.SyncedAt); t != nil {
		view["synced_at"] = t
	}
	return view
}

// GetGithubConnection returns the GitHub login state, or status "none".
func (h *Handler) GetGithubConnection(w http.ResponseWriter, r *http.Request) {
	userID, ok := githubUserID(w, r)
	if !ok {
		return
	}
	conn, err := h.queries.GetGithubConnection(r.Context(), userID)
	if errors.Is(err, pgx.ErrNoRows) {
		utils.RespondJSON(w, http.StatusOK, map[string]any{"status": "none"})
		return
	}
	if err != nil {
		utils.RespondJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not read the GitHub connection"})
		return
	}
	utils.RespondJSON(w, http.StatusOK, connectionView(conn))
}

// ConnectGithub starts GitHub's device login. The worker asks GitHub for a
// one-time code and stores it; the dashboard polls GetGithubConnection for it.
func (h *Handler) ConnectGithub(w http.ResponseWriter, r *http.Request) {
	userID, ok := githubUserID(w, r)
	if !ok {
		return
	}
	var body struct {
		IncludePrivate bool `json:"include_private"`
	}
	// An empty body means the default: public repositories only.
	if r.Body != nil {
		_ = json.NewDecoder(r.Body).Decode(&body)
	}
	if err := h.queries.RequestGithubConnection(r.Context(), repository.RequestGithubConnectionParams{
		UserID:         userID,
		IncludePrivate: body.IncludePrivate,
	}); err != nil {
		utils.RespondJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not start the GitHub login"})
		return
	}
	utils.RespondJSON(w, http.StatusAccepted, map[string]any{"status": "requested"})
}

// DisconnectGithub deletes the stored token, the repository list and every
// pulled commit and pull request. Brag documents already written are kept.
func (h *Handler) DisconnectGithub(w http.ResponseWriter, r *http.Request) {
	userID, ok := githubUserID(w, r)
	if !ok {
		return
	}
	if err := h.queries.DeleteGithubRepos(r.Context(), userID); err != nil {
		utils.RespondJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not delete the pulled GitHub data"})
		return
	}
	if _, err := h.queries.DeleteGithubConnection(r.Context(), userID); err != nil {
		utils.RespondJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not delete the GitHub connection"})
		return
	}
	utils.RespondJSON(w, http.StatusOK, map[string]any{"status": "none"})
}

// ListGithubRepos returns the repositories the user has contributed to, with
// their commit counts and whether each is selected.
func (h *Handler) ListGithubRepos(w http.ResponseWriter, r *http.Request) {
	userID, ok := githubUserID(w, r)
	if !ok {
		return
	}
	rows, err := h.queries.ListGithubRepos(r.Context(), userID)
	if err != nil {
		utils.RespondJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not list repositories"})
		return
	}
	repos := make([]map[string]any, 0, len(rows))
	for _, row := range rows {
		repo := map[string]any{
			"id":           row.ID,
			"full_name":    row.FullName,
			"owner":        row.Owner,
			"owner_type":   row.OwnerType,
			"is_private":   row.IsPrivate,
			"is_fork":      row.IsFork,
			"description":  textOrEmpty(row.Description),
			"selected":     row.Selected,
			"pulled_count": row.PulledCount,
		}
		if row.CommitCount.Valid {
			repo["commit_count"] = row.CommitCount.Int32
		}
		if t := timeOrNil(row.LastCommitAt); t != nil {
			repo["last_commit_at"] = t
		}
		if t := timeOrNil(row.SyncedAt); t != nil {
			repo["synced_at"] = t
		}
		repos = append(repos, repo)
	}
	utils.RespondJSON(w, http.StatusOK, map[string]any{"repos": repos})
}

// RefreshGithubRepos asks the worker to list the repositories again.
func (h *Handler) RefreshGithubRepos(w http.ResponseWriter, r *http.Request) {
	userID, ok := githubUserID(w, r)
	if !ok {
		return
	}
	rows, err := h.queries.RequestGithubRepoListing(r.Context(), userID)
	if err != nil {
		utils.RespondJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not queue the repository listing"})
		return
	}
	if rows == 0 {
		utils.RespondJSON(w, http.StatusConflict, map[string]string{"error": "GitHub is not connected, or a listing is already running"})
		return
	}
	utils.RespondJSON(w, http.StatusAccepted, map[string]any{"repos_status": "requested"})
}

// SetGithubRepoSelection stores which repositories may be pulled. The ids
// given become the whole selection; every other repository is unselected.
func (h *Handler) SetGithubRepoSelection(w http.ResponseWriter, r *http.Request) {
	userID, ok := githubUserID(w, r)
	if !ok {
		return
	}
	var body struct {
		RepoIDs []int64 `json:"repo_ids"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		utils.RespondJSON(w, http.StatusBadRequest, map[string]string{"error": "repo_ids is required (it may be empty)"})
		return
	}
	if body.RepoIDs == nil {
		body.RepoIDs = []int64{}
	}
	if err := h.queries.SetGithubRepoSelection(r.Context(), repository.SetGithubRepoSelectionParams{
		SelectedIds: body.RepoIDs,
		UserID:      userID,
	}); err != nil {
		utils.RespondJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not save the selection"})
		return
	}
	utils.RespondJSON(w, http.StatusOK, map[string]any{"selected": len(body.RepoIDs)})
}

// SyncGithub asks the worker to pull commits and merged pull requests for
// the selected repositories.
func (h *Handler) SyncGithub(w http.ResponseWriter, r *http.Request) {
	userID, ok := githubUserID(w, r)
	if !ok {
		return
	}
	rows, err := h.queries.RequestGithubSync(r.Context(), userID)
	if err != nil {
		utils.RespondJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not queue the pull"})
		return
	}
	if rows == 0 {
		utils.RespondJSON(w, http.StatusConflict, map[string]string{"error": "GitHub is not connected, or a pull is already running"})
		return
	}
	utils.RespondJSON(w, http.StatusAccepted, map[string]any{"sync_status": "requested"})
}

// ListBragDocuments returns every brag document without its text.
func (h *Handler) ListBragDocuments(w http.ResponseWriter, r *http.Request) {
	userID, ok := githubUserID(w, r)
	if !ok {
		return
	}
	rows, err := h.queries.ListBragDocuments(r.Context(), userID)
	if err != nil {
		utils.RespondJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not list brag documents"})
		return
	}
	docs := make([]map[string]any, 0, len(rows))
	for _, row := range rows {
		docs = append(docs, map[string]any{
			"id":             row.ID,
			"scope":          row.Scope,
			"scope_kind":     row.ScopeKind,
			"cv_company":     textOrEmpty(row.CvCompany),
			"use_as_project": row.UseAsProject,
			"status":         row.Status,
			"stats":          rawJSONOrNil(row.Stats),
			"error":          textOrEmpty(row.Error),
			"requested_at":   timeOrNil(row.RequestedAt),
			"generated_at":   timeOrNil(row.GeneratedAt),
			"has_markdown":   row.HasMarkdown,
		})
	}
	utils.RespondJSON(w, http.StatusOK, map[string]any{"documents": docs})
}

// bragScopes picks the scopes to write: the ones asked for when they have
// selected repositories behind them, or all available when none are asked for.
func bragScopes(available []repository.ListBragScopesRow, wanted []string) []repository.ListBragScopesRow {
	if len(wanted) == 0 {
		return available
	}
	want := make(map[string]bool, len(wanted))
	for _, scope := range wanted {
		want[strings.ToLower(strings.TrimSpace(scope))] = true
	}
	var picked []repository.ListBragScopesRow
	for _, scope := range available {
		if want[strings.ToLower(scope.Scope)] {
			picked = append(picked, scope)
		}
	}
	return picked
}

// GenerateBragDocuments queues one brag document per organisation or
// personal repository that has selected repositories. "scopes" narrows it.
func (h *Handler) GenerateBragDocuments(w http.ResponseWriter, r *http.Request) {
	userID, ok := githubUserID(w, r)
	if !ok {
		return
	}
	var body struct {
		Scopes []string `json:"scopes"`
	}
	if r.Body != nil {
		_ = json.NewDecoder(r.Body).Decode(&body)
	}
	available, err := h.queries.ListBragScopes(r.Context(), userID)
	if err != nil {
		utils.RespondJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not read the selected repositories"})
		return
	}
	scopes := bragScopes(available, body.Scopes)
	if len(scopes) == 0 {
		utils.RespondJSON(w, http.StatusConflict, map[string]string{"error": "select at least one repository first"})
		return
	}
	for _, scope := range scopes {
		if err := h.queries.RequestBragDocument(r.Context(), repository.RequestBragDocumentParams{
			UserID:    userID,
			Scope:     scope.Scope,
			ScopeKind: scope.ScopeKind,
		}); err != nil {
			utils.RespondJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not queue the brag documents"})
			return
		}
	}
	utils.RespondJSON(w, http.StatusAccepted, map[string]any{"requested": len(scopes)})
}

// bragDocumentID reads {id} from the path, or writes a 400 and returns false.
func bragDocumentID(w http.ResponseWriter, r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		utils.RespondJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid brag document id"})
		return 0, false
	}
	return id, true
}

// GetBragDocument returns one brag document with its Markdown text.
func (h *Handler) GetBragDocument(w http.ResponseWriter, r *http.Request) {
	userID, ok := githubUserID(w, r)
	if !ok {
		return
	}
	id, ok := bragDocumentID(w, r)
	if !ok {
		return
	}
	doc, err := h.queries.GetBragDocument(r.Context(), repository.GetBragDocumentParams{ID: id, UserID: userID})
	if err != nil {
		utils.RespondJSON(w, http.StatusNotFound, map[string]string{"error": "brag document not found"})
		return
	}
	utils.RespondJSON(w, http.StatusOK, map[string]any{
		"id":             doc.ID,
		"scope":          doc.Scope,
		"scope_kind":     doc.ScopeKind,
		"cv_company":     textOrEmpty(doc.CvCompany),
		"use_as_project": doc.UseAsProject,
		"status":         doc.Status,
		"markdown":       textOrEmpty(doc.Markdown),
		"stats":          rawJSONOrNil(doc.Stats),
		"error":          textOrEmpty(doc.Error),
		"requested_at":   timeOrNil(doc.RequestedAt),
		"generated_at":   timeOrNil(doc.GeneratedAt),
	})
}

// bragUpdate is what the dashboard may change on a brag document.
type bragUpdate struct {
	// CvCompany is the employer or project on the CV the document belongs to; empty clears it.
	CvCompany *string `json:"cv_company"`
	// UseAsProject says whether a personal repository's document may become a
	// Projects entry on tailored CVs.
	UseAsProject *bool `json:"use_as_project"`
}

// parseBragUpdate reads the request body. At least one field must be present.
func parseBragUpdate(body io.Reader) (bragUpdate, error) {
	var update bragUpdate
	if err := json.NewDecoder(body).Decode(&update); err != nil {
		return update, errors.New("the request body is not valid JSON")
	}
	if update.CvCompany == nil && update.UseAsProject == nil {
		return update, errors.New("send cv_company (empty clears it), use_as_project, or both")
	}
	if update.CvCompany != nil {
		trimmed := strings.TrimSpace(*update.CvCompany)
		update.CvCompany = &trimmed
	}
	return update, nil
}

// UpdateBragDocument sets the employer or project on the CV the document
// belongs to, and whether a personal repository's document may be offered as a
// project on tailored CVs.
func (h *Handler) UpdateBragDocument(w http.ResponseWriter, r *http.Request) {
	userID, ok := githubUserID(w, r)
	if !ok {
		return
	}
	id, ok := bragDocumentID(w, r)
	if !ok {
		return
	}
	update, err := parseBragUpdate(r.Body)
	if err != nil {
		utils.RespondJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	saved := map[string]any{}
	if update.CvCompany != nil {
		rows, err := h.queries.SetBragDocumentCompany(r.Context(), repository.SetBragDocumentCompanyParams{
			CvCompany: *update.CvCompany,
			ID:        id,
			UserID:    userID,
		})
		if err != nil {
			utils.RespondJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not save the company"})
			return
		}
		if rows == 0 {
			utils.RespondJSON(w, http.StatusNotFound, map[string]string{"error": "brag document not found"})
			return
		}
		saved["cv_company"] = *update.CvCompany
	}
	if update.UseAsProject != nil {
		rows, err := h.queries.SetBragDocumentUseAsProject(r.Context(), repository.SetBragDocumentUseAsProjectParams{
			UseAsProject: *update.UseAsProject,
			ID:           id,
			UserID:       userID,
		})
		if err != nil {
			utils.RespondJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not save the project setting"})
			return
		}
		if rows == 0 {
			utils.RespondJSON(w, http.StatusNotFound, map[string]string{"error": "brag document not found"})
			return
		}
		saved["use_as_project"] = *update.UseAsProject
	}
	utils.RespondJSON(w, http.StatusOK, saved)
}

// DeleteBragDocument removes one brag document.
func (h *Handler) DeleteBragDocument(w http.ResponseWriter, r *http.Request) {
	userID, ok := githubUserID(w, r)
	if !ok {
		return
	}
	id, ok := bragDocumentID(w, r)
	if !ok {
		return
	}
	rows, err := h.queries.DeleteBragDocument(r.Context(), repository.DeleteBragDocumentParams{ID: id, UserID: userID})
	if err != nil {
		utils.RespondJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not delete the brag document"})
		return
	}
	if rows == 0 {
		utils.RespondJSON(w, http.StatusNotFound, map[string]string{"error": "brag document not found"})
		return
	}
	utils.RespondJSON(w, http.StatusOK, map[string]any{"deleted": id})
}

package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sort"
	"strings"
	"time"

	"yardmaster/internal/audit"
	"yardmaster/internal/auth"
	"yardmaster/internal/deploy"
	"yardmaster/internal/routing"
	"yardmaster/internal/secrets"
	"yardmaster/internal/usage"
)

// ---- overview and usage ----

func (s *Server) handleOverview(w http.ResponseWriter, r *http.Request, u *auth.User) {
	f := usage.Filter{Days: 1}
	summary, err := s.Ledger.Summarize(r.Context(), f)
	if err != nil {
		logErr(w, err)
		return
	}
	byUser, err := s.Ledger.ByUser(r.Context(), f)
	if err != nil {
		logErr(w, err)
		return
	}
	if len(byUser) > 5 {
		byUser = byUser[:5]
	}
	errs, err := s.Ledger.Recent(r.Context(), usage.Filter{Days: 7}, true, 10)
	if err != nil {
		logErr(w, err)
		return
	}
	_, _, ready := s.Router.Deployment()
	writeJSON(w, http.StatusOK, map[string]any{
		"switchyard": s.routerStatus(),
		"live":       s.Metrics.Points(),
		"today":      summary,
		"top_users":  byUser,
		"errors":     errs,
		"configured": ready,
	})
}

// handleAdminUsage is total usage and usage per user through a filter.
func (s *Server) handleAdminUsage(w http.ResponseWriter, r *http.Request, u *auth.User) {
	f := usage.Filter{Days: queryInt(r, "days", 30), UserName: r.URL.Query().Get("user")}
	summary, err := s.Ledger.Summarize(r.Context(), f)
	if err != nil {
		logErr(w, err)
		return
	}
	byUser, err := s.Ledger.ByUser(r.Context(), usage.Filter{Days: f.Days})
	if err != nil {
		logErr(w, err)
		return
	}
	recent, err := s.Ledger.Recent(r.Context(), f, r.URL.Query().Get("errors") == "1", 100)
	if err != nil {
		logErr(w, err)
		return
	}
	monthly, err := s.Ledger.Monthly(r.Context(), f.UserName)
	if err != nil {
		logErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"summary": summary, "by_user": byUser, "recent": recent, "monthly": monthly,
	})
}

// ---- users ----

func (s *Server) handleUsers(w http.ResponseWriter, r *http.Request, u *auth.User) {
	users, err := s.Auth.Users(r.Context())
	if err != nil {
		logErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"users": users})
}

func (s *Server) handleCreateUser(w http.ResponseWriter, r *http.Request, admin *auth.User) {
	var in struct {
		Username    string `json:"username"`
		DisplayName string `json:"display_name"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	nu, temp, err := s.Auth.CreateUser(r.Context(), in.Username, in.DisplayName)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	s.record(r, admin, audit.UserCreated, nu.Username)
	// Shown to the admin once, to hand over.
	writeJSON(w, http.StatusOK, map[string]any{"user": nu, "temporary_password": temp})
}

func (s *Server) handleResetPassword(w http.ResponseWriter, r *http.Request, admin *auth.User) {
	id, ok := pathID(w, r, "user")
	if !ok {
		return
	}
	target, err := s.Auth.UserByID(r.Context(), id)
	if err != nil {
		writeError(w, http.StatusNotFound, "no such user")
		return
	}
	if target.Source != auth.SourceBuiltin {
		writeError(w, http.StatusBadRequest, "this user signs in through the proxy")
		return
	}
	if target.ID == admin.ID {
		writeError(w, http.StatusBadRequest, "change your own password from your account menu instead")
		return
	}
	temp, err := s.Auth.ResetPassword(r.Context(), id)
	if err != nil {
		logErr(w, err)
		return
	}
	s.record(r, admin, audit.PasswordReset, target.Username)
	writeJSON(w, http.StatusOK, map[string]any{"temporary_password": temp})
}

func (s *Server) handleSetActive(w http.ResponseWriter, r *http.Request, admin *auth.User) {
	id, ok := pathID(w, r, "user")
	if !ok {
		return
	}
	var in struct {
		Active bool `json:"active"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	target, err := s.Auth.UserByID(r.Context(), id)
	if err != nil {
		writeError(w, http.StatusNotFound, "no such user")
		return
	}
	if err := s.Auth.SetActive(r.Context(), id, in.Active); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	action := audit.UserDeactivated
	if in.Active {
		action = audit.UserReactivated
	}
	s.record(r, admin, action, target.Username)
	writeOK(w)
}

func (s *Server) handleDeleteUser(w http.ResponseWriter, r *http.Request, admin *auth.User) {
	id, ok := pathID(w, r, "user")
	if !ok {
		return
	}
	u, err := s.Auth.DeleteUser(r.Context(), id)
	if errors.Is(err, auth.ErrNotFound) {
		writeError(w, http.StatusNotFound, "no such user")
		return
	}
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	// The name can be given to someone else, who mustn't see this person's usage.
	now := time.Now()
	s.Ledger.RelabelUser(u.ID, u.Username, deletedLabel(u.Username, now), now)
	s.record(r, admin, audit.UserDeleted, u.Username)
	writeOK(w)
}

// deletedLabel is what a deleted user's usage is filed under. It can't be anyone's
// username, which never holds spaces or brackets.
func deletedLabel(name string, at time.Time) string {
	return name + " (deleted " + at.UTC().Format(time.DateTime) + ")"
}

// ---- deployment ----

const deploymentDraft = "deployment.model"

func (s *Server) draft(ctx context.Context) (*deploy.Deployment, error) {
	var model deploy.Deployment
	_, err := s.DB.GetSetting(ctx, deploymentDraft, &model)
	return &model, err
}

func (s *Server) handleDeployment(w http.ResponseWriter, r *http.Request, u *auth.User) {
	model, err := s.draft(r.Context())
	if err != nil {
		logErr(w, err)
		return
	}
	applied, at, ready := s.Router.Deployment()
	writeJSON(w, http.StatusOK, map[string]any{
		"model": model, "applied": applied, "applied_at": at, "configured": ready,
		"formats": deploy.Formats, "openai_efforts": deploy.OpenAIEfforts, "anthropic_efforts": deploy.AnthropicEfforts,
	})
}

func (s *Server) handleSaveModel(w http.ResponseWriter, r *http.Request, u *auth.User) {
	var model deploy.Deployment
	if !readJSON(w, r, &model) {
		return
	}
	if err := s.DB.SetSetting(r.Context(), deploymentDraft, &model); err != nil {
		logErr(w, err)
		return
	}
	writeOK(w)
}

type candidate struct {
	Model *deploy.Deployment `json:"model"`
}

func (s *Server) handlePreview(w http.ResponseWriter, r *http.Request, u *auth.User) {
	var candidate candidate
	if !readJSON(w, r, &candidate) {
		return
	}
	if candidate.Model == nil {
		writeError(w, http.StatusBadRequest, "deployment is required")
		return
	}
	persisted, _, ready := s.Router.Deployment()
	current, _ := json.MarshalIndent(persisted, "", "  ")
	next, _ := json.MarshalIndent(candidate.Model, "", "  ")
	diff := deploy.Diff(string(current), string(next))
	preview := map[string]any{"diff": diff, "deployment": candidate.Model, "changed": !ready || deploy.Changed(diff)}
	if err := s.Router.Preview(candidate.Model); err != nil {
		preview["errors"] = err.Error()
	}
	writeJSON(w, http.StatusOK, preview)
}

func (s *Server) handleApply(w http.ResponseWriter, r *http.Request, u *auth.User) {
	var candidate candidate
	if !readJSON(w, r, &candidate) {
		return
	}
	if candidate.Model == nil {
		writeError(w, http.StatusBadRequest, "deployment is required")
		return
	}
	s.applyMu.Lock()
	defer s.applyMu.Unlock()
	previous, _, _ := s.Router.Deployment()
	var appliedWarning *routing.AppliedWarning
	if err := s.Router.Apply(r.Context(), candidate.Model); err != nil && !errors.As(err, &appliedWarning) {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	var warnings []string
	if appliedWarning != nil {
		warnings = append(warnings, appliedWarning.Error())
	}
	if err := s.DB.SetSetting(context.WithoutCancel(r.Context()), deploymentDraft, candidate.Model); err != nil {
		warnings = append(warnings, "Deployment applied. Could not save the draft.")
	}
	s.record(r, u, audit.ConfigApplied, deploy.ChangeSummary(previous, candidate.Model))
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "warning": strings.Join(warnings, " ")})
}

func (s *Server) handleHistory(w http.ResponseWriter, r *http.Request, u *auth.User) {
	history, err := s.Router.History()
	if err != nil {
		logErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"history": history})
}

func (s *Server) handleHistoryConfig(w http.ResponseWriter, r *http.Request, u *auth.User) {
	model, err := s.Router.HistoryDeployment(r.PathValue("id"))
	if err != nil {
		writeError(w, http.StatusNotFound, "unknown history entry")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"model": model})
}

type keyStatus struct {
	Name   string   `json:"name"`
	Status string   `json:"status"`
	UsedBy []string `json:"used_by"`
}

func (s *Server) handleKeys(w http.ResponseWriter, r *http.Request, u *auth.User) {
	draft, err := s.draft(r.Context())
	if err != nil {
		logErr(w, err)
		return
	}
	applied, _, _ := s.Router.Deployment()
	used := map[string][]string{}
	for _, model := range []*deploy.Deployment{draft, applied} {
		if model == nil {
			continue
		}
		for _, c := range model.Clients {
			if c.Auth == deploy.AuthKey && c.KeyEnv != "" && !slices.Contains(used[c.KeyEnv], c.Name) {
				used[c.KeyEnv] = append(used[c.KeyEnv], c.Name)
			}
		}
	}
	for _, name := range strings.Split(r.URL.Query().Get("names"), ",") {
		if name = strings.TrimSpace(name); secrets.ValidName(name) {
			if _, exists := used[name]; !exists {
				used[name] = []string{}
			}
		}
	}
	managed, err := s.Keys.ManagedNames()
	if err != nil {
		logErr(w, err)
		return
	}
	for _, name := range managed {
		if _, exists := used[name]; !exists {
			used[name] = []string{}
		}
	}
	out := []keyStatus{}
	for name, clients := range used {
		status, err := s.Keys.Status(name)
		if err != nil {
			logErr(w, err)
			return
		}
		sort.Strings(clients)
		out = append(out, keyStatus{Name: name, Status: status, UsedBy: clients})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	writeJSON(w, http.StatusOK, map[string]any{"keys": out, "encrypted": s.Keys.Encrypted()})
}

func (s *Server) handleSetKey(w http.ResponseWriter, r *http.Request, u *auth.User) {
	var in struct {
		Value string `json:"value"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	name := r.PathValue("name")
	var warning *routing.KeySavedWarning
	if err := s.Router.SetKey(name, strings.TrimSpace(in.Value)); err != nil && !errors.As(err, &warning) {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	s.record(r, u, audit.KeySet, name)
	if warning != nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "warning": warning.Error()})
		return
	}
	writeOK(w)
}

func (s *Server) handleDeleteKey(w http.ResponseWriter, r *http.Request, u *auth.User) {
	name := r.PathValue("name")
	if err := s.Router.DeleteKey(name); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	s.record(r, u, audit.KeyDeleted, name)
	writeOK(w)
}

func (s *Server) routerStatus() map[string]any {
	_, at, ready := s.Router.Deployment()
	state := "not_configured"
	if ready {
		state = "up"
	}
	return map[string]any{"state": state, "applied_at": at, "backend": "wasm", "version": s.Settings.SwitchyardVersion}
}

func (s *Server) handleRouter(w http.ResponseWriter, r *http.Request, u *auth.User) {
	status := s.routerStatus()
	status["targets"] = s.Metrics.Targets()
	writeJSON(w, http.StatusOK, status)
}

const playgroundLabel = "(playground)"

func (s *Server) handlePlayground(w http.ResponseWriter, r *http.Request, u *auth.User) {
	var in struct {
		Route   string `json:"route"`
		Message string `json:"message"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	if in.Route == "" || strings.TrimSpace(in.Message) == "" {
		writeError(w, http.StatusBadRequest, "pick a route and write a message")
		return
	}
	body, _ := json.Marshal(map[string]any{
		"model": in.Route, "messages": []map[string]string{{"role": "user", "content": in.Message}},
	})
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
	defer cancel()
	start := time.Now()
	var batch usage.Batch
	raw, rejected := s.Router.Invoke(ctx, routing.Invocation{Path: "/v1/chat/completions", Body: body, Decide: true, Batch: &batch})
	status := http.StatusOK
	if rejected != nil {
		status = rejected.Status
		raw, _ = json.Marshal(map[string]any{"error": map[string]string{"message": rejected.Message}})
	}
	attempts := batch.Freeze(false)
	s.Metrics.ObserveAttempts(attempts)
	s.Ledger.AddGateway(usage.GatewayEvent{
		RequestID: fmt.Sprintf("ym-playground-%d", start.UnixNano()), At: start, UserName: playgroundLabel,
		TokenName: "playground (" + u.Username + ")", Route: in.Route, Status: status,
		LatencyMS: time.Since(start).Milliseconds(),
	}, attempts...)
	writeJSON(w, http.StatusOK, map[string]any{
		"status": status, "elapsed_ms": time.Since(start).Milliseconds(), "result": raw,
	})
}

// ---- prices ----

func (s *Server) handlePrices(w http.ResponseWriter, r *http.Request, u *auth.User) {
	type row struct {
		Target  string       `json:"target"`
		ModelID string       `json:"model_id"`
		Price   *usage.Price `json:"price"`
	}
	prices := map[string]usage.Price{}
	for _, p := range s.Prices.All() {
		prices[p.Target] = p
	}
	out := []row{}
	seen := map[string]bool{}
	if model, _, ready := s.Router.Deployment(); ready {
		for _, target := range model.Targets {
			name := target.Name
			rw := row{Target: name, ModelID: target.ModelID}
			if pr, ok := prices[name]; ok {
				rw.Price = &pr
			}
			out = append(out, rw)
			seen[name] = true
		}
	}
	// Prices for targets no longer in the config stay visible so they can be removed.
	for name, pr := range prices {
		if !seen[name] {
			out = append(out, row{Target: name, Price: &pr})
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"prices": out})
}

func (s *Server) handleSetPrice(w http.ResponseWriter, r *http.Request, u *auth.User) {
	var p usage.Price
	if !readJSON(w, r, &p) {
		return
	}
	p.Target = r.PathValue("target")
	if err := s.Prices.Set(r.Context(), p); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	s.record(r, u, audit.PriceSet, fmt.Sprintf("%s: %s %.4g in / %.4g cached / %.4g cache write / %.4g out per 1M",
		p.Target, strings.ToUpper(p.Currency), p.Input, p.Cached, p.CacheWrite, p.Output))
	writeOK(w)
}

func (s *Server) handleDeletePrice(w http.ResponseWriter, r *http.Request, u *auth.User) {
	target := r.PathValue("target")
	if err := s.Prices.Delete(r.Context(), target); err != nil {
		logErr(w, err)
		return
	}
	s.record(r, u, audit.PriceDeleted, target)
	writeOK(w)
}

// ---- audit ----

func (s *Server) handleAudit(w http.ResponseWriter, r *http.Request, u *auth.User) {
	q := r.URL.Query()
	entries, err := s.Audit.Query(r.Context(), q.Get("actor"), q.Get("action"), int64(queryInt(r, "before", 0)), queryInt(r, "limit", 100))
	if err != nil {
		logErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"entries": entries})
}

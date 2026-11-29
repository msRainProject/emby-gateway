package api

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	"relay/internal/storage"
	"relay/internal/transport"
	"relay/internal/upstream"
)

type testUpstreamTransportRequest struct {
	ItemID    string `json:"item_id"`
	ItemTitle string `json:"item_title"`
	ClientUA  string `json:"client_ua"`
}

func (h *Handler) handleTestUpstreamTransport(w http.ResponseWriter, r *http.Request) {
	if h.deps.Transport == nil || h.deps.UpstreamClient == nil || h.deps.Accounts == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "transport service unavailable")
		return
	}
	id := strings.TrimSpace(chi.URLParam(r, "id"))
	if id == "" {
		writeError(w, http.StatusBadRequest, "invalid_id", "upstream id is required")
		return
	}

	up, err := h.deps.Store.GetUpstreamByID(r.Context(), id)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			writeError(w, http.StatusNotFound, "not_found", "upstream not found")
			return
		}
		h.deps.Logger.Error("get upstream for transport test failed", "upstream_id", id, "err", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to load upstream")
		return
	}

	var req testUpstreamTransportRequest
	if r.Body != nil {
		if err := decodeJSON(w, r, &req); err != nil && !errors.Is(err, io.EOF) {
			return
		}
	}

	cc, credRow, err := h.buildTransportProbeCallContext(r.Context(), *up)
	if err != nil {
		writeError(w, http.StatusBadRequest, "no_upstream_account", err.Error())
		return
	}
	cc.ClientIP = h.resolveClientIP(r)

	report, chk, probeErr := h.deps.Transport.ProbeUpstream(r.Context(), cc, transport.ProbeOptions{
		ItemID:        strings.TrimSpace(req.ItemID),
		ItemTitle:     strings.TrimSpace(req.ItemTitle),
		ClientUA:      strings.TrimSpace(req.ClientUA),
		PersistResult: true,
	})
	if probeErr == nil && report != nil && !report.AuthOK &&
		strings.Contains(report.FailureReason, string(upstream.CategoryTokenExpired)) &&
		strings.TrimSpace(cc.Account.UpstreamUsername) != "" && cc.Password != "" {
		if authResp, authErr := h.deps.UpstreamClient.AuthenticateByName(r.Context(), cc, cc.Account.UpstreamUsername, cc.Password); authErr == nil && authResp != nil && strings.TrimSpace(authResp.AccessToken) != "" {
			uid := strings.TrimSpace(authResp.User.ID)
			if uid == "" {
				uid = cc.Account.UpstreamUserID
			}
			expectedEncPw := ""
			if credRow != nil {
				expectedEncPw = credRow.EncryptedPassword
			}
			_, _ = h.deps.Accounts.SaveAuthResultIfCredMatches(r.Context(), cc.Account.ID, expectedEncPw, uid, "active", "", authResp.AccessToken)
			cc.AccessToken = authResp.AccessToken
			cc.Account.UpstreamUserID = uid
			report, chk, probeErr = h.deps.Transport.ProbeUpstream(r.Context(), cc, transport.ProbeOptions{
				ItemID:        strings.TrimSpace(req.ItemID),
				ItemTitle:     strings.TrimSpace(req.ItemTitle),
				ClientUA:      strings.TrimSpace(req.ClientUA),
				PersistResult: true,
			})
		}
	}
	if probeErr != nil {
		h.deps.Logger.Warn("transport probe error", "upstream_id", up.ID, "err", probeErr)
		writeError(w, http.StatusBadGateway, "transport_probe_failed", "transport probe failed")
		return
	}

	ac, _ := authFromContext(r.Context())
	actorID := ""
	if ac.User != nil {
		actorID = ac.User.ID
	}
	h.recordAudit(r.Context(), "upstream_api", "info", actorID, up.ID, cc.ClientIP.ClientRealIP, "upstream.transport_test",
		fmt.Sprintf("Transport probe for %q: status=%s recommended=%s", up.Name, report.Status, report.RecommendedMode),
		map[string]any{
			"status":           report.Status,
			"recommended_mode": report.RecommendedMode,
			"has_cdn_redirect": report.HasCDNRedirect,
			"range_supported":  report.RangeSupported,
			"redirect_hops":    report.RedirectHops,
		},
	)

	var updatedItem *upstreamListItem
	if freshUp, getErr := h.deps.Store.GetUpstreamByID(r.Context(), up.ID); getErr == nil && freshUp != nil {
		if item, buildErr := h.buildUpstreamListItem(r.Context(), *freshUp, 0); buildErr == nil {
			updatedItem = &item
		}
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"report":   report,
		"check":    chk,
		"upstream": updatedItem,
	})
}

func (h *Handler) handleListUpstreamTransportChecks(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(chi.URLParam(r, "id"))
	if id == "" {
		writeError(w, http.StatusBadRequest, "invalid_id", "upstream id is required")
		return
	}
	if _, err := h.deps.Store.GetUpstreamByID(r.Context(), id); err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			writeError(w, http.StatusNotFound, "not_found", "upstream not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to load upstream")
		return
	}
	limit := 10
	if raw := strings.TrimSpace(r.URL.Query().Get("limit")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			limit = n
		}
	}
	checks, err := h.deps.Store.ListUpstreamTransportChecks(r.Context(), id, limit)
	if err != nil {
		h.deps.Logger.Error("list upstream transport checks failed", "upstream_id", id, "err", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to load transport checks")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": checks})
}

func (h *Handler) buildTransportProbeCallContext(ctx context.Context, up storage.Upstream) (upstream.CallContext, *storage.UpstreamCredential, error) {
	accs, err := h.deps.Store.ListUpstreamAccounts(ctx, up.ID)
	if err != nil {
		return upstream.CallContext{}, nil, err
	}
	sort.SliceStable(accs, func(i, j int) bool {
		if accs[i].Enabled != accs[j].Enabled {
			return accs[i].Enabled
		}
		return accs[i].Status == "active" && accs[j].Status != "active"
	})
	var chosen *storage.UpstreamAccount
	for i := range accs {
		if accs[i].Enabled && accs[i].Status != "disabled" {
			a := accs[i]
			chosen = &a
			break
		}
	}
	if chosen == nil {
		return upstream.CallContext{}, nil, errors.New("no enabled upstream account configured for transport test")
	}
	_, credRow, err := h.deps.Store.GetUpstreamAccountWithCred(ctx, chosen.ID)
	if err != nil {
		return upstream.CallContext{}, nil, err
	}
	creds, err := h.deps.Accounts.DecryptCredentials(*credRow)
	if err != nil {
		return upstream.CallContext{}, nil, errors.New("failed to decrypt upstream credentials")
	}
	cc := upstream.CallContext{
		Upstream:    up,
		Account:     *chosen,
		AccessToken: creds.AccessToken,
		Password:    creds.Password,
	}
	if cc.AccessToken == "" && strings.TrimSpace(chosen.UpstreamUsername) != "" && creds.Password != "" {
		if authResp, authErr := h.deps.UpstreamClient.AuthenticateByName(ctx, cc, chosen.UpstreamUsername, creds.Password); authErr == nil && authResp != nil && strings.TrimSpace(authResp.AccessToken) != "" {
			uid := strings.TrimSpace(authResp.User.ID)
			if uid == "" {
				uid = chosen.UpstreamUserID
			}
			_, _ = h.deps.Accounts.SaveAuthResultIfCredMatches(ctx, chosen.ID, credRow.EncryptedPassword, uid, "active", "", authResp.AccessToken)
			cc.AccessToken = authResp.AccessToken
			cc.Account.UpstreamUserID = uid
		}
	}
	return cc, credRow, nil
}

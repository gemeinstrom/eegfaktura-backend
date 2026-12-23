package api

import (
	"errors"
	"net/http"
	"strings"

	"at.ourproject/vfeeg-backend/api/middleware"
	"at.ourproject/vfeeg-backend/model"
)

// "Bankdaten übernehmen" (konzept-bankdaten-plattform-gemeinschaft.md): the bank data of every community into its
// member of the platform community. Superuser-only routes of the bulk change router (InitBulkChangeRouter), so the
// admin host reaches them under /api/bulkchange/… like the bulk change. The platform community comes from the
// header tenant. IBAN, owner and bank name are never logged and never answered in clear text.

// respondBankError answers like the bulk change, with texts of this page: the lock (409), body limit (413) and
// failure texts of the bulk change name rules, tariffs and creditor ids.
func respondBankError(w http.ResponseWriter, r *http.Request, tenant string, err error) {
	var ve *model.VfeegError
	if errors.As(err, &ve) {
		switch ve.Code {
		case model.CodeBulkLocked:
			err = model.ErrBulkLocked(errors.New("Für diese Gemeinschaft läuft gerade eine andere Änderung. Nichts " +
				"geändert; bitte gleich noch einmal versuchen."))
		case model.CodeBulkTooLarge:
			err = model.ErrBulkTooLarge(errors.New("Die Anfrage ist zu groß (höchstens 2 MiB). Nichts geändert."))
		}
	}
	respondOpsError(w, r, tenant, err, "Die Bankdaten wurden nicht übernommen; es wurde nichts geändert.",
		"Ob die Bankdaten übernommen wurden, ist unklar. Bitte die Vorschau neu laden und prüfen.")
}

// bankPlatformOnly: both routes work on the platform community only; any other tenant is 400.
func bankPlatformOnly(tenant string) error {
	if !strings.EqualFold(strings.TrimSpace(tenant), model.BankPlatformTenant) {
		return model.ErrBulkRule(errors.New("Bankdaten übernehmen gibt es nur für die Plattform-Gemeinschaft " +
			model.BankPlatformTenant + "."))
	}
	return nil
}

// bankDataPreview takes no body: the plan depends on the community only.
func (h *BulkChangeHandler) bankDataPreview() middleware.JWTHandlerFunc {
	return func(w http.ResponseWriter, r *http.Request, _ *middleware.PlatformClaims, tenant string) {
		if err := bankPlatformOnly(tenant); err != nil {
			respondBankError(w, r, tenant, err)
			return
		}
		eeg, err := h.db.BulkEeg(r.Context(), tenant)
		if err != nil {
			respondBankError(w, r, tenant, err)
			return
		}
		plan, err := h.db.BankDataPreview(r.Context(), eeg)
		if err != nil {
			respondBankError(w, r, tenant, err)
			return
		}
		respondWithJSON(w, http.StatusOK, plan)
	}
}

func (h *BulkChangeHandler) bankDataApply() middleware.JWTHandlerFunc {
	return func(w http.ResponseWriter, r *http.Request, claims *middleware.PlatformClaims, tenant string) {
		// the token's user goes into lastModifiedBy, as in the bulk change
		if strings.TrimSpace(claims.Username) == "" {
			respondBankError(w, r, tenant, model.ErrBulkNoUser(errors.New("Im Anmelde-Token fehlt der Benutzername; "+
				"die Bankdaten werden nicht übernommen.")))
			return
		}
		if err := bankPlatformOnly(tenant); err != nil {
			respondBankError(w, r, tenant, err)
			return
		}
		eeg, err := h.db.BulkEeg(r.Context(), tenant)
		if err != nil {
			respondBankError(w, r, tenant, err)
			return
		}
		var req model.BankApplyRequest
		if err := decodeBulk(w, r, &req); err != nil {
			respondBankError(w, r, tenant, err)
			return
		}
		if err := req.ValidateItems(); err != nil {
			respondBankError(w, r, tenant, err)
			return
		}
		res, err := h.db.BankDataApply(r.Context(), eeg, claims.Username, &req)
		if err != nil {
			respondBankError(w, r, tenant, err)
			return
		}
		respondWithJSON(w, http.StatusOK, res)
	}
}

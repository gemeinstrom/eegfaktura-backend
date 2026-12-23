package api

import (
	"context"
	"encoding/json"
	"net/http"

	"at.ourproject/vfeeg-backend/model"
	log "github.com/sirupsen/logrus"
)

type HttpError struct {
	Code    int    `json:"code"`
	Error   string `json:"error"`
	Message string `json:"message"`
}

// Codes of the BadProcessError answers of the handlers. Several answers share a number (the web shows the text).
const (
	codeEegUpdateFailed       = 1002 // PUT /eeg
	codeImportForm            = 1050 // POST /import/masterdata: multipart form unreadable
	codeImportFile            = 1051 // POST /import/masterdata: no file in the form
	codeExportFailed          = 1051 // GET /export/masterdata: workbook could not be created
	codeImportFailed          = 1052 // POST /import/masterdata: the import failed
	codeExportMasterdataRead  = 1059 // GET /export/masterdata: tariffs could not be read
	codeNotificationIdInvalid = 1054 // GET /notifications/{id}: id is no number
	codeNotificationsRead     = 1055 // GET /notifications/{id}: could not be read
	codeGridOperatorsRead     = 1055 // GET /gridoperators: could not be read
	codeRegisterMeteringPoint = 1111 // POST register metering point: refused
)

func BadProcessError(code int, message string) *HttpError {
	return &HttpError{
		code,
		"Bad Process",
		message,
	}
}

func respondWithJSON(w http.ResponseWriter, code int, payload interface{}) {
	response, _ := json.Marshal(payload)

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	w.Write(response)
}

func respondWithError(w http.ResponseWriter, httpCode int, message string) {
	respondWithJSON(w, httpCode, map[string]string{"error": message})
}

func respondWithStatus(w http.ResponseWriter, code int) {
	w.WriteHeader(code)
}

func respondWithHttpError(w http.ResponseWriter, httpCode int, error *HttpError) {
	respondWithJSON(w, httpCode, map[string]interface{}{"error": error})
}

func respondWith(ctx context.Context, w http.ResponseWriter, httpCode int, tenant string, data interface{}) {
	switch e := data.(type) {
	case *model.VfeegError:
		log.WithContext(ctx).WithField("tenant", tenant).WithField("code", e.Code).WithError(e).Error(e.Error())
		respondWithUserText(w, httpCode, e)
		return
	default:
		respondWithJSON(w, httpCode, data)
	}
}

// respondWithUserText answers with the code and the text of e for the user; the caller logs.
func respondWithUserText(w http.ResponseWriter, httpCode int, e *model.VfeegError) {
	text := model.UserText(e)
	respondWithHttpError(w, httpCode, &HttpError{Error: text, Code: e.Code, Message: text})
}

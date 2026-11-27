// Authenticated Discovery HTTP reads only the last atomically published X catalog.
package handler

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/starcat-app/starcat-discovery-api/internal/store"
	"github.com/starcat-app/starcat-discovery-api/internal/xprojects"
)

// XProjectsHandler keeps directory refresh separate from collection.
type XProjectsHandler struct {
	database *store.SQLiteStore
	service  *xprojects.Service
}

func NewXProjectsHandler(database *store.SQLiteStore, service *xprojects.Service) *XProjectsHandler {
	return &XProjectsHandler{database: database, service: service}
}

func (handler *XProjectsHandler) Catalog(writer http.ResponseWriter, request *http.Request) {
	body, err := handler.database.XProjectCatalogJSON(request.Context())
	writeXProjectRead(writer, request, body, err)
}

func (handler *XProjectsHandler) Sources(writer http.ResponseWriter, request *http.Request) {
	repoID, repoErr := strconv.ParseInt(request.PathValue("gh_repo_id"), 10, 64)
	revision, revisionErr := strconv.ParseInt(request.URL.Query().Get("revision"), 10, 64)
	if repoErr != nil || revisionErr != nil || repoID <= 0 || revision <= 0 {
		WriteError(writer, http.StatusBadRequest, "INVALID_ARGUMENTS", "Repository ID and revision must be positive integers", nil)
		return
	}
	body, err := handler.database.XProjectSourcesJSON(request.Context(), repoID, revision)
	writeXProjectRead(writer, request, body, err)
}

func writeXProjectRead(writer http.ResponseWriter, request *http.Request, body []byte, err error) {
	switch {
	case errors.Is(err, store.ErrXProjectRevisionChanged):
		WriteError(writer, http.StatusConflict, "X_PROJECTS_REVISION_CHANGED", "Reload the catalog before requesting sources", nil)
	case errors.Is(err, sql.ErrNoRows):
		WriteError(writer, http.StatusNotFound, "X_PROJECTS_NOT_FOUND", "Repository is not in this catalog", nil)
	case err != nil:
		WriteError(writer, http.StatusServiceUnavailable, "X_PROJECTS_UNAVAILABLE", "X project catalog unavailable", nil)
	default:
		etag := fmt.Sprintf(`"%x"`, sha256.Sum256(body))
		writer.Header().Set("ETag", "W/"+etag)
		writer.Header().Set("Cache-Control", "private, no-cache")
		writer.Header().Set("Vary", "Accept-Encoding")
		for match := range strings.SplitSeq(request.Header.Get("If-None-Match"), ",") {
			match = strings.TrimSpace(match)
			if match == "*" || strings.TrimPrefix(match, "W/") == etag {
				writer.WriteHeader(http.StatusNotModified)
				return
			}
		}
		writer.Header().Set("Content-Type", "application/json; charset=utf-8")
		if strings.Contains(strings.ToLower(request.Header.Get("Accept-Encoding")), "gzip") {
			if encoded := gzipEncode(body); len(encoded) > 0 {
				writer.Header().Set("Content-Encoding", "gzip")
				body = encoded
			}
		}
		_, _ = writer.Write(body)
	}
}

// Sync is an admin-only operation, never callable by refreshing the public directory.
func (handler *XProjectsHandler) Sync(writer http.ResponseWriter, request *http.Request) {
	ctx, cancel := context.WithTimeout(request.Context(), xprojects.RunTimeout)
	defer cancel()
	revision, err := handler.service.Sync(ctx)
	switch {
	case errors.Is(err, xprojects.ErrDisabled):
		WriteError(writer, http.StatusServiceUnavailable, "X_PROJECTS_COLLECTION_DISABLED", "Collection requires explicit authorization", nil)
	case errors.Is(err, xprojects.ErrBusy), errors.Is(err, store.ErrXProjectRevisionChanged):
		WriteError(writer, http.StatusConflict, "X_PROJECTS_SYNC_CONFLICT", "An X project collection run is already active or published", nil)
	case errors.Is(err, xprojects.ErrCooldown):
		WriteError(writer, http.StatusTooManyRequests, "X_PROJECTS_UPSTREAM_COOLDOWN", "X collection is waiting for upstream cooldown", nil)
	case err != nil:
		WriteError(writer, http.StatusBadGateway, "X_PROJECTS_SYNC_FAILED", "Collection failed; previous catalog retained", nil)
	default:
		WriteJSON(writer, map[string]int64{"revision": revision})
	}
}

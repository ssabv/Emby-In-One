package backend

import (
	"errors"
	"net/http"
)

func (a *App) handleAdminIDMappingsRebuild(w http.ResponseWriter, _ *http.Request) {
	if a.IDStore == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "ID mapping storage is unavailable"})
		return
	}
	result, err := a.IDStore.RebuildDatabase()
	if err != nil {
		if a.Logger != nil {
			a.Logger.Errorf("ID mapping database rebuild failed: %v", err)
		}
		status := http.StatusInternalServerError
		message := "ID mapping database rebuild failed"
		if errors.Is(err, errIDStoreNotPersistent) {
			status = http.StatusServiceUnavailable
			message = "ID mapping database is not persistent"
		}
		writeJSON(w, status, map[string]any{"error": message})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"success":           true,
		"backupFile":        result.BackupFile,
		"clearedMappings":   result.ClearedMappings,
		"clearedAdditional": result.ClearedAdditional,
		"idMappings":        a.IDStore.Stats(),
	})
}

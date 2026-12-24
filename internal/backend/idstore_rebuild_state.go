package backend

import (
	"errors"
	"fmt"
	"strconv"
)

var (
	errIDRebuildStateInvalidPlan = errors.New("ID rebuild state: invalid rekey plan")
	errIDRebuildStateUnmapped    = errors.New("ID rebuild state: stable item is unmapped")
	errIDRebuildStateConflict    = errors.New("ID rebuild state: rekey conflict")
)

// idRebuildStateMapping describes one physical copy before and after an ID
// rebuild. Multiple rows may name the same OldVirtualID: every physical copy
// of one virtual item must point at the same NewVirtualID.
type idRebuildStateMapping struct {
	OldVirtualID string
	ServerID     string
	OriginalID   string
	NewVirtualID string
}

type idRebuildStateRekeyResult struct {
	WatchProgress         int64
	ItemPreferences       int64
	LocalMediaListEntries int64
	EpisodeInventory      int64
}

type idRebuildPhysicalKey struct {
	ServerID   string
	OriginalID string
}

type idRebuildWatchRow struct {
	ProxyUserID     string
	VirtualItemID   string
	ServerID        string
	OriginalItemID  string
	SeriesVirtualID string
	SeriesOriginal  string
}

type idRebuildPreferenceRow struct {
	ProxyUserID   string
	VirtualItemID string
}

type idRebuildListEntryRow struct {
	EntryID       string
	ItemVirtualID string
}

type idRebuildInventoryRow struct {
	ServerID          string
	SeriesOriginalID  string
	SourceViewHash    string
	Generation        int64
	EpisodeOriginalID string
	VirtualItemID     string
}

// rekeyPersistentIDState atomically changes persisted virtual references in
// user_watch_progress (item and series), user_item_preferences,
// local_media_list_entries and episode_inventory_entries. image_sources and
// id_resource_parents are rebuild-owned derived caches and are intentionally
// not rekeyed here because RebuildDatabase clears them. The caller builds
// mappings while the old ID registry is still available, then supplies the
// newly minted IDs. The helper never consults the IDStore or calls a resolver
// while SQLite is locked, so it can also be used by RebuildDatabase while that
// method holds both store locks.
func rekeyPersistentIDState(db *sqliteDB, mappings []idRebuildStateMapping) (*idRebuildStateRekeyResult, error) {
	if db == nil {
		return nil, errors.New("ID rebuild state: database is nil")
	}
	var result *idRebuildStateRekeyResult
	err := db.withWriteTx(func() error {
		var err error
		result, err = rekeyPersistentIDStateInTransaction(db, mappings)
		return err
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// rekeyPersistentIDStateInTransaction is the integration seam for
// RebuildDatabase. It requires db.mu to be held and an active write transaction;
// the savepoint keeps every earlier table update rollback-safe if a later table
// is malformed or rejects an update.
func rekeyPersistentIDStateInTransaction(db *sqliteDB, mappings []idRebuildStateMapping) (*idRebuildStateRekeyResult, error) {
	if db == nil {
		return nil, errors.New("ID rebuild state: database is nil")
	}
	if err := db.exec("SAVEPOINT id_rebuild_state_rekey"); err != nil {
		return nil, err
	}
	result, err := rekeyPersistentIDStateWithoutSavepoint(db, mappings)
	if err != nil {
		rollbackErr := db.exec("ROLLBACK TO SAVEPOINT id_rebuild_state_rekey")
		releaseErr := db.exec("RELEASE SAVEPOINT id_rebuild_state_rekey")
		return nil, errors.Join(err, rollbackErr, releaseErr)
	}
	if err := db.exec("RELEASE SAVEPOINT id_rebuild_state_rekey"); err != nil {
		releaseErr := err
		rollbackErr := db.exec("ROLLBACK TO SAVEPOINT id_rebuild_state_rekey")
		cleanupErr := db.exec("RELEASE SAVEPOINT id_rebuild_state_rekey")
		return nil, errors.Join(releaseErr, rollbackErr, cleanupErr)
	}
	return result, nil
}

func rekeyPersistentIDStateWithoutSavepoint(db *sqliteDB, mappings []idRebuildStateMapping) (*idRebuildStateRekeyResult, error) {
	physical, virtual, err := indexIDRebuildStateMappings(mappings)
	if err != nil {
		return nil, err
	}
	result := &idRebuildStateRekeyResult{}
	usedTemps := make(map[string]struct{})
	if err := rekeyWatchProgress(db, physical, virtual, usedTemps, result); err != nil {
		return nil, err
	}
	if err := rekeyItemPreferences(db, virtual, usedTemps, result); err != nil {
		return nil, err
	}
	if err := rekeyLocalMediaListEntries(db, virtual, usedTemps, result); err != nil {
		return nil, err
	}
	if err := rekeyEpisodeInventory(db, physical, virtual, usedTemps, result); err != nil {
		return nil, err
	}
	return result, nil
}

func indexIDRebuildStateMappings(mappings []idRebuildStateMapping) (map[idRebuildPhysicalKey]string, map[string]string, error) {
	physical := make(map[idRebuildPhysicalKey]string, len(mappings))
	virtual := make(map[string]string, len(mappings))
	for _, mapping := range mappings {
		if mapping.OldVirtualID == "" || mapping.OriginalID == "" || mapping.NewVirtualID == "" {
			return nil, nil, fmt.Errorf("%w: all IDs and original keys are required", errIDRebuildStateInvalidPlan)
		}
		key := idRebuildPhysicalKey{ServerID: mapping.ServerID, OriginalID: mapping.OriginalID}
		if previous, ok := physical[key]; ok && previous != mapping.NewVirtualID {
			return nil, nil, fmt.Errorf("%w: %s@%s maps to both %s and %s", errIDRebuildStateConflict, mapping.OriginalID, mapping.ServerID, previous, mapping.NewVirtualID)
		}
		physical[key] = mapping.NewVirtualID
		if previous, ok := virtual[mapping.OldVirtualID]; ok && previous != mapping.NewVirtualID {
			return nil, nil, fmt.Errorf("%w: virtual ID %s maps to both %s and %s", errIDRebuildStateConflict, mapping.OldVirtualID, previous, mapping.NewVirtualID)
		}
		virtual[mapping.OldVirtualID] = mapping.NewVirtualID
	}
	return physical, virtual, nil
}

func stableIDRebuildTarget(physical map[idRebuildPhysicalKey]string, virtual map[string]string, serverID, originalID, oldVirtualID string) (string, error) {
	if originalID != "" {
		if target, ok := physical[idRebuildPhysicalKey{ServerID: serverID, OriginalID: originalID}]; ok {
			return target, nil
		}
	}
	if oldVirtualID != "" {
		if target, ok := virtual[oldVirtualID]; ok {
			return target, nil
		}
	}
	return "", fmt.Errorf("%w: %s@%s (virtual %s)", errIDRebuildStateUnmapped, originalID, serverID, oldVirtualID)
}

func tableExistsInRebuild(db *sqliteDB, table string) (bool, error) {
	return tableExists(db, table)
}

func rekeyWatchProgress(db *sqliteDB, physical map[idRebuildPhysicalKey]string, virtual map[string]string, usedTemps map[string]struct{}, result *idRebuildStateRekeyResult) error {
	exists, err := tableExistsInRebuild(db, "user_watch_progress")
	if err != nil || !exists {
		return err
	}
	stmt, err := db.prepare(`SELECT proxy_user_id, virtual_item_id, server_id, original_item_id, series_virtual_id, series_original_id FROM user_watch_progress`)
	if err != nil {
		return err
	}
	defer stmt.finalize()
	var rows []idRebuildWatchRow
	for {
		hasRow, stepErr := stmt.step()
		if stepErr != nil {
			return stepErr
		}
		if !hasRow {
			break
		}
		rows = append(rows, idRebuildWatchRow{
			ProxyUserID: stmt.columnText(0), VirtualItemID: stmt.columnText(1),
			ServerID: stmt.columnText(2), OriginalItemID: stmt.columnText(3),
			SeriesVirtualID: stmt.columnText(4), SeriesOriginal: stmt.columnText(5),
		})
	}
	destinations := make(map[struct{ user, id string }]string, len(rows))
	newIDs := make([]struct{ item, series string }, len(rows))
	for i, row := range rows {
		item, targetErr := stableIDRebuildTarget(physical, virtual, row.ServerID, row.OriginalItemID, row.VirtualItemID)
		if targetErr != nil {
			return targetErr
		}
		series := row.SeriesVirtualID
		if series != "" {
			series, targetErr = stableIDRebuildTarget(physical, virtual, row.ServerID, row.SeriesOriginal, row.SeriesVirtualID)
			if targetErr != nil {
				return targetErr
			}
		}
		key := struct{ user, id string }{row.ProxyUserID, item}
		if previous, ok := destinations[key]; ok && previous != row.VirtualItemID {
			return fmt.Errorf("%w: watch progress for user %s would share virtual ID %s", errIDRebuildStateConflict, row.ProxyUserID, item)
		}
		destinations[key] = row.VirtualItemID
		newIDs[i] = struct{ item, series string }{item: item, series: series}
	}
	for i, row := range rows {
		if newIDs[i].item == row.VirtualItemID && newIDs[i].series == row.SeriesVirtualID {
			continue
		}
		temp := newIDRebuildTemporaryID(usedTemps, row.VirtualItemID)
		if err := db.execParams(`UPDATE user_watch_progress SET virtual_item_id = ? WHERE proxy_user_id = ? AND virtual_item_id = ?`, temp, row.ProxyUserID, row.VirtualItemID); err != nil {
			return err
		}
		if err := db.execParams(`UPDATE user_watch_progress SET virtual_item_id = ?, series_virtual_id = ? WHERE proxy_user_id = ? AND virtual_item_id = ?`, newIDs[i].item, newIDs[i].series, row.ProxyUserID, temp); err != nil {
			return err
		}
		result.WatchProgress++
	}
	return nil
}

func rekeyItemPreferences(db *sqliteDB, virtual map[string]string, usedTemps map[string]struct{}, result *idRebuildStateRekeyResult) error {
	exists, err := tableExistsInRebuild(db, "user_item_preferences")
	if err != nil || !exists {
		return err
	}
	stmt, err := db.prepare(`SELECT proxy_user_id, virtual_item_id FROM user_item_preferences`)
	if err != nil {
		return err
	}
	defer stmt.finalize()
	rows := []idRebuildPreferenceRow{}
	for {
		hasRow, stepErr := stmt.step()
		if stepErr != nil {
			return stepErr
		}
		if !hasRow {
			break
		}
		rows = append(rows, idRebuildPreferenceRow{ProxyUserID: stmt.columnText(0), VirtualItemID: stmt.columnText(1)})
	}
	destinations := make(map[struct{ user, id string }]string, len(rows))
	newIDs := make([]string, len(rows))
	for i, row := range rows {
		target, targetErr := stableIDRebuildTarget(nil, virtual, "", "", row.VirtualItemID)
		if targetErr != nil {
			return targetErr
		}
		key := struct{ user, id string }{row.ProxyUserID, target}
		if previous, ok := destinations[key]; ok && previous != row.VirtualItemID {
			return fmt.Errorf("%w: item preference for user %s would share virtual ID %s", errIDRebuildStateConflict, row.ProxyUserID, target)
		}
		destinations[key] = row.VirtualItemID
		newIDs[i] = target
	}
	for i, row := range rows {
		if newIDs[i] == row.VirtualItemID {
			continue
		}
		temp := newIDRebuildTemporaryID(usedTemps, row.VirtualItemID)
		if err := db.execParams(`UPDATE user_item_preferences SET virtual_item_id = ? WHERE proxy_user_id = ? AND virtual_item_id = ?`, temp, row.ProxyUserID, row.VirtualItemID); err != nil {
			return err
		}
		if err := db.execParams(`UPDATE user_item_preferences SET virtual_item_id = ? WHERE proxy_user_id = ? AND virtual_item_id = ?`, newIDs[i], row.ProxyUserID, temp); err != nil {
			return err
		}
		result.ItemPreferences++
	}
	return nil
}

func rekeyLocalMediaListEntries(db *sqliteDB, virtual map[string]string, usedTemps map[string]struct{}, result *idRebuildStateRekeyResult) error {
	exists, err := tableExistsInRebuild(db, "local_media_list_entries")
	if err != nil || !exists {
		return err
	}
	stmt, err := db.prepare(`SELECT id, item_virtual_id FROM local_media_list_entries`)
	if err != nil {
		return err
	}
	defer stmt.finalize()
	rows := []idRebuildListEntryRow{}
	for {
		hasRow, stepErr := stmt.step()
		if stepErr != nil {
			return stepErr
		}
		if !hasRow {
			break
		}
		rows = append(rows, idRebuildListEntryRow{EntryID: stmt.columnText(0), ItemVirtualID: stmt.columnText(1)})
	}
	for _, row := range rows {
		target, targetErr := stableIDRebuildTarget(nil, virtual, "", "", row.ItemVirtualID)
		if targetErr != nil {
			return targetErr
		}
		if target == row.ItemVirtualID {
			continue
		}
		temp := newIDRebuildTemporaryID(usedTemps, row.ItemVirtualID)
		if err := db.execParams(`UPDATE local_media_list_entries SET item_virtual_id = ? WHERE id = ?`, temp, row.EntryID); err != nil {
			return err
		}
		if err := db.execParams(`UPDATE local_media_list_entries SET item_virtual_id = ? WHERE id = ?`, target, row.EntryID); err != nil {
			return err
		}
		result.LocalMediaListEntries++
	}
	return nil
}

func rekeyEpisodeInventory(db *sqliteDB, physical map[idRebuildPhysicalKey]string, virtual map[string]string, usedTemps map[string]struct{}, result *idRebuildStateRekeyResult) error {
	exists, err := tableExistsInRebuild(db, "episode_inventory_entries")
	if err != nil || !exists {
		return err
	}
	stmt, err := db.prepare(`SELECT server_id, series_original_id, source_view_hash, generation, episode_original_id, virtual_item_id FROM episode_inventory_entries`)
	if err != nil {
		return err
	}
	defer stmt.finalize()
	rows := []idRebuildInventoryRow{}
	for {
		hasRow, stepErr := stmt.step()
		if stepErr != nil {
			return stepErr
		}
		if !hasRow {
			break
		}
		rows = append(rows, idRebuildInventoryRow{
			ServerID: stmt.columnText(0), SeriesOriginalID: stmt.columnText(1),
			SourceViewHash: stmt.columnText(2), Generation: stmt.columnInt64(3),
			EpisodeOriginalID: stmt.columnText(4), VirtualItemID: stmt.columnText(5),
		})
	}
	for _, row := range rows {
		target, targetErr := stableIDRebuildTarget(physical, virtual, row.ServerID, row.EpisodeOriginalID, row.VirtualItemID)
		if targetErr != nil {
			return targetErr
		}
		if target == row.VirtualItemID {
			continue
		}
		temp := newIDRebuildTemporaryID(usedTemps, row.VirtualItemID)
		if err := db.execParams(`UPDATE episode_inventory_entries SET virtual_item_id = ? WHERE server_id = ? AND series_original_id = ? AND source_view_hash = ? AND generation = ? AND episode_original_id = ?`, temp, row.ServerID, row.SeriesOriginalID, row.SourceViewHash, row.Generation, row.EpisodeOriginalID); err != nil {
			return err
		}
		if err := db.execParams(`UPDATE episode_inventory_entries SET virtual_item_id = ? WHERE server_id = ? AND series_original_id = ? AND source_view_hash = ? AND generation = ? AND episode_original_id = ?`, target, row.ServerID, row.SeriesOriginalID, row.SourceViewHash, row.Generation, row.EpisodeOriginalID); err != nil {
			return err
		}
		result.EpisodeInventory++
	}
	return nil
}

func newIDRebuildTemporaryID(used map[string]struct{}, original string) string {
	for index := 0; ; index++ {
		candidate := "__id_rebuild_tmp__" + strconv.Itoa(index) + "_" + original
		if _, exists := used[candidate]; exists {
			continue
		}
		used[candidate] = struct{}{}
		return candidate
	}
}

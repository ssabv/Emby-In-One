package backend

import (
	"errors"
	"testing"
)

func TestRekeyPersistentIDStateUsesPhysicalKeysAcrossStateTables(t *testing.T) {
	ids, err := NewIDStore(t.TempDir(), nil, "server-a", "server-b")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ids.Close() }()
	watch, err := NewWatchStore(ids.DB(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := newLocalMediaListsStore(ids.DB(), nil); err != nil {
		t.Fatal(err)
	}
	if _, err := newEpisodeInventoryStore(ids.DB(), nil); err != nil {
		t.Fatal(err)
	}

	oldEpisode := ids.GetOrCreateVirtualID("episode-a", "server-a")
	oldSeries := ids.GetOrCreateVirtualID("series-a", "server-a")
	oldInventoryEpisode := ids.GetOrCreateVirtualID("episode-b", "server-b")
	newEpisode := "new-episode-a"
	newSeries := "new-series-a"
	newInventoryEpisode := "new-episode-b"

	if err := dbInsertRebuildStateFixture(ids.DB(), oldEpisode, oldSeries, oldInventoryEpisode); err != nil {
		t.Fatal(err)
	}
	mappings := []idRebuildStateMapping{
		{OldVirtualID: oldEpisode, ServerID: "server-a", OriginalID: "episode-a", NewVirtualID: newEpisode},
		{OldVirtualID: oldEpisode, ServerID: "server-b", OriginalID: "episode-a-copy", NewVirtualID: newEpisode},
		{OldVirtualID: oldSeries, ServerID: "server-a", OriginalID: "series-a", NewVirtualID: newSeries},
		{OldVirtualID: oldInventoryEpisode, ServerID: "server-b", OriginalID: "episode-b", NewVirtualID: newInventoryEpisode},
	}
	result, err := rekeyPersistentIDState(ids.DB(), mappings)
	if err != nil {
		t.Fatalf("rekey state: %v", err)
	}
	if result.WatchProgress != 1 || result.ItemPreferences != 1 || result.LocalMediaListEntries != 1 || result.EpisodeInventory != 1 {
		t.Fatalf("unexpected rekey counts: %#v", result)
	}
	if progress, err := watch.GetProgress("user-a", newEpisode); err != nil || progress == nil || progress.SeriesVirtualID != newSeries {
		t.Fatalf("watch progress was not rekeyed: progress=%#v error=%v", progress, err)
	}
	if progress, err := watch.GetProgress("user-a", oldEpisode); err != nil || progress != nil {
		t.Fatalf("old watch progress survived: progress=%#v error=%v", progress, err)
	}
	preferences, err := watch.GetItemPreferences("user-a", []string{newEpisode, oldEpisode})
	if err != nil {
		t.Fatal(err)
	}
	if preferences[newEpisode].HideRevision == 0 || preferences[oldEpisode].HideRevision != 0 {
		t.Fatalf("preferences were not rekeyed: %#v", preferences)
	}
	var listItem, inventoryItem string
	if err := ids.DB().withReadLock(func() error {
		listItem, err = queryRebuildStateText(ids.DB(), `SELECT item_virtual_id FROM local_media_list_entries WHERE id = 'entry-a'`)
		if err != nil {
			return err
		}
		inventoryItem, err = queryRebuildStateText(ids.DB(), `SELECT virtual_item_id FROM episode_inventory_entries WHERE episode_original_id = 'episode-b'`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if listItem != newEpisode || inventoryItem != newInventoryEpisode {
		t.Fatalf("other state tables were not rekeyed: list=%q inventory=%q", listItem, inventoryItem)
	}
}

func TestRekeyPersistentIDStateRejectsConflictsWithoutChanges(t *testing.T) {
	ids, err := NewIDStore(t.TempDir(), nil, "server-a")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ids.Close() }()
	watch, err := NewWatchStore(ids.DB(), nil)
	if err != nil {
		t.Fatal(err)
	}
	first := ids.GetOrCreateVirtualID("episode-a", "server-a")
	second := ids.GetOrCreateVirtualID("episode-b", "server-a")
	if err := ids.DB().withWriteTx(func() error {
		return ids.DB().exec(`
			INSERT INTO user_item_preferences (proxy_user_id, virtual_item_id, hide_from_resume, hide_revision) VALUES ('user-a', '` + first + `', 1, 1);
			INSERT INTO user_item_preferences (proxy_user_id, virtual_item_id, hide_from_resume, hide_revision) VALUES ('user-a', '` + second + `', 0, 2);
		`)
	}); err != nil {
		t.Fatal(err)
	}
	_, err = rekeyPersistentIDState(ids.DB(), []idRebuildStateMapping{
		{OldVirtualID: first, ServerID: "server-a", OriginalID: "episode-a", NewVirtualID: "same-target"},
		{OldVirtualID: second, ServerID: "server-a", OriginalID: "episode-b", NewVirtualID: "same-target"},
	})
	if !errors.Is(err, errIDRebuildStateConflict) {
		t.Fatalf("error=%v want rekey conflict", err)
	}
	preferences, err := watch.GetItemPreferences("user-a", []string{first, second, "same-target"})
	if err != nil {
		t.Fatal(err)
	}
	if len(preferences) != 2 || preferences[first].HideRevision != 1 || preferences[second].HideRevision != 2 {
		t.Fatalf("conflict changed preferences: %#v", preferences)
	}
}

func TestRekeyPersistentIDStateRollsBackEarlierTableOnLaterFailure(t *testing.T) {
	ids, err := NewIDStore(t.TempDir(), nil, "server-a")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ids.Close() }()
	watch, err := NewWatchStore(ids.DB(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := newLocalMediaListsStore(ids.DB(), nil); err != nil {
		t.Fatal(err)
	}
	old := ids.GetOrCreateVirtualID("episode-a", "server-a")
	if err := dbInsertRebuildStateFixture(ids.DB(), old, "", ""); err != nil {
		t.Fatal(err)
	}
	if err := ids.DB().withWriteTx(func() error {
		return ids.DB().exec(`CREATE TRIGGER fail_rebuild_state AFTER UPDATE OF item_virtual_id ON local_media_list_entries BEGIN SELECT RAISE(ABORT, 'forced rekey failure'); END`)
	}); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = ids.DB().withWriteTx(func() error { return ids.DB().exec(`DROP TRIGGER fail_rebuild_state`) })
	}()
	_, err = rekeyPersistentIDState(ids.DB(), []idRebuildStateMapping{{
		OldVirtualID: old, ServerID: "server-a", OriginalID: "episode-a", NewVirtualID: "new-episode-a",
	}})
	if err == nil {
		t.Fatal("rekey unexpectedly succeeded")
	}
	if progress, err := watch.GetProgress("user-a", old); err != nil || progress == nil {
		t.Fatalf("watch update was not rolled back: progress=%#v error=%v", progress, err)
	}
	if progress, err := watch.GetProgress("user-a", "new-episode-a"); err != nil || progress != nil {
		t.Fatalf("rolled-back target watch row exists: progress=%#v error=%v", progress, err)
	}
}

func dbInsertRebuildStateFixture(db *sqliteDB, episode, series, inventoryEpisode string) error {
	return db.withWriteTx(func() error {
		if episode != "" {
			if err := db.execParams(`INSERT INTO user_watch_progress (proxy_user_id, virtual_item_id, server_id, original_item_id, item_type, series_virtual_id, series_original_id) VALUES (?, ?, 'server-a', 'episode-a', 'Episode', ?, 'series-a')`, "user-a", episode, series); err != nil {
				return err
			}
			if err := db.execParams(`INSERT INTO user_item_preferences (proxy_user_id, virtual_item_id, hide_from_resume, hide_revision) VALUES ('user-a', ?, 1, 1)`, episode); err != nil {
				return err
			}
			if err := db.execParams(`INSERT INTO local_media_list_entries (id, list_id, item_virtual_id, ordinal) VALUES ('entry-a', 'list-a', ?, 0)`, episode); err != nil {
				return err
			}
		}
		if inventoryEpisode != "" {
			if err := db.execParams(`INSERT INTO episode_inventory_entries (server_id, series_original_id, source_view_hash, generation, episode_original_id, season_original_id, season_number, episode_number, virtual_item_id, metadata_json) VALUES ('server-b', 'series-b', 'view-a', 1, 'episode-b', 'season-b', 1, 1, ?, '{}')`, inventoryEpisode); err != nil {
				return err
			}
		}
		return nil
	})
}

func queryRebuildStateText(db *sqliteDB, query string) (string, error) {
	stmt, err := db.prepare(query)
	if err != nil {
		return "", err
	}
	defer stmt.finalize()
	hasRow, err := stmt.step()
	if err != nil {
		return "", err
	}
	if !hasRow {
		return "", errors.New("query returned no row")
	}
	return stmt.columnText(0), nil
}

package backend

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

var errIDStoreNotPersistent = errors.New("ID mappings are not stored in SQLite")

type idStoreRebuildResult struct {
	BackupFile        string
	ClearedMappings   int64
	ClearedAdditional int64
}

// RebuildDatabase snapshots the shared database, clears persisted ID state and
// its in-memory indexes, and compacts the database. Unrelated tables and the
// server identity registry remain available to the running process.
func (s *IDStore) RebuildDatabase() (*idStoreRebuildResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.db == nil || !s.persistent {
		return nil, errIDStoreNotPersistent
	}
	if s.dataDir == "" || s.dbPath == "" {
		return nil, errors.New("ID mappings database path is unavailable")
	}

	db := s.db
	db.mu.Lock()
	defer db.mu.Unlock()
	if err := db.checkStateLocked(); err != nil {
		return nil, err
	}
	if !db.conn.Autocommit() {
		return nil, errors.New("ID mappings database has an open transaction")
	}

	backupPath, err := s.backupDatabaseLocked(db)
	if err != nil {
		return nil, err
	}
	clearedAdditional, err := countRowsLocked(db, "id_additional_instances")
	if err != nil {
		return nil, fmt.Errorf("count additional ID mappings: %w", err)
	}
	clearedMappings, err := countRowsLocked(db, "id_mappings")
	if err != nil {
		return nil, fmt.Errorf("count ID mappings: %w", err)
	}

	if err := db.conn.Exec("BEGIN IMMEDIATE"); err != nil {
		return nil, fmt.Errorf("begin ID mapping reset: %w", err)
	}
	rollback := func(cause error) error {
		return errors.Join(cause, db.conn.Exec("ROLLBACK"))
	}
	if err := db.conn.Exec("DELETE FROM id_additional_instances"); err != nil {
		return nil, rollback(fmt.Errorf("clear additional ID mappings: %w", err))
	}
	if err := db.conn.Exec("DELETE FROM id_mappings"); err != nil {
		return nil, rollback(fmt.Errorf("clear ID mappings: %w", err))
	}
	for _, table := range []string{"id_resource_parents", "image_sources"} {
		exists, err := tableExists(db, table)
		if err != nil {
			return nil, rollback(fmt.Errorf("check %s table: %w", table, err))
		}
		if exists {
			if err := db.conn.Exec("DELETE FROM " + table); err != nil {
				return nil, rollback(fmt.Errorf("clear %s: %w", table, err))
			}
		}
	}
	if err := db.conn.Exec("COMMIT"); err != nil {
		return nil, rollback(fmt.Errorf("commit ID mapping reset: %w", err))
	}
	s.virtualToOriginal = make(map[string]*idEntry)
	s.originalToVirtual = make(map[string]string)
	s.originalIDToVirtual = make(map[string][]string)
	s.resourceParents = make(map[resourceRelationKey]resourceParentSet)
	s.imageSources = make(map[string]imageSourceEntry)
	s.displaySources = make(map[string]AdditionalInstance)
	s.displaySourcesPrev = nil
	s.activeStreamServer = make(map[string]activeStreamEntry)
	if s.imageOrder != nil {
		s.imageOrder = newImageSourceOrder(s.imageOrder.limit)
	}
	s.bumpAliasGenerationLocked()
	s.aliasChanges = nil
	s.aliasChangeFloor = s.aliasGen.Load()
	if err := db.conn.Exec("VACUUM"); err != nil {
		return nil, fmt.Errorf("compact mappings database: %w", err)
	}

	return &idStoreRebuildResult{
		BackupFile:        filepath.Base(backupPath),
		ClearedMappings:   clearedMappings,
		ClearedAdditional: clearedAdditional,
	}, nil
}

func (s *IDStore) backupDatabaseLocked(db *sqliteDB) (string, error) {
	stamp := time.Now().Format("20060102-150405")
	for suffix := 0; ; suffix++ {
		name := fmt.Sprintf("mappings-backup-%s", stamp)
		if suffix > 0 {
			name += fmt.Sprintf("-%d", suffix)
		}
		path := filepath.Join(s.dataDir, name+".db")
		if _, err := os.Stat(path); err == nil {
			continue
		} else if !os.IsNotExist(err) {
			return "", fmt.Errorf("inspect mappings backup path: %w", err)
		}
		intoPath := strings.ReplaceAll(path, "'", "''")
		if err := db.conn.Exec("VACUUM INTO '" + intoPath + "'"); err != nil {
			if _, statErr := os.Stat(path); statErr == nil {
				continue
			}
			return "", fmt.Errorf("backup mappings database: %w", err)
		}
		if err := chmodPrivateStrict(path); err != nil {
			return "", errors.Join(err, removeIfExists(path))
		}
		return path, nil
	}
}

func countRowsLocked(db *sqliteDB, table string) (int64, error) {
	stmt, err := db.conn.Prepare("SELECT COUNT(*) FROM " + table)
	if err != nil {
		return 0, err
	}
	defer stmt.Finalize()
	row, err := stmt.Step()
	if err != nil {
		return 0, err
	}
	if !row {
		return 0, errors.New("count query returned no row")
	}
	return stmt.ColumnInt64(0), nil
}

func removeIfExists(path string) error {
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

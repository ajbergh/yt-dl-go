package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func migrationLegacySource(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	store, err := openJobStore(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.close(); err != nil {
		t.Fatal(err)
	}
	return root
}

// migrationDestination builds a real initialized destination database and
// removes the migration snapshot directory so the destination looks like a
// data root created by a normal application run.
func migrationDestination(t *testing.T, statements ...string) string {
	t.Helper()
	root := filepath.Join(t.TempDir(), "destination")
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	store, err := openJobStore(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, statement := range statements {
		if _, err := store.db.Exec(statement); err != nil {
			_ = store.close()
			t.Fatalf("prepare destination %q: %v", statement, err)
		}
	}
	if err := store.close(); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if entry.Name() != "state.db" {
			if err := os.RemoveAll(filepath.Join(root, entry.Name())); err != nil {
				t.Fatal(err)
			}
		}
	}
	return root
}

func TestLegacyMigrationAllowsUntouchedInitializedDestination(t *testing.T) {
	legacy := migrationLegacySource(t)
	target := migrationDestination(t)
	if err := migrateLegacyData(legacy, target); err != nil {
		t.Fatalf("untouched initialized destination blocked migration: %v", err)
	}
	if _, err := os.Stat(filepath.Join(target, "state.db")); err != nil {
		t.Fatalf("migrated database missing: %v", err)
	}
}

func TestLegacyMigrationRejectsDestinationWithUserState(t *testing.T) {
	for _, test := range []struct {
		name       string
		statements []string
	}{
		{
			name:       "saved settings",
			statements: []string{`UPDATE app_settings SET download_location='/custom/library' WHERE id=1`},
		},
		{
			name:       "settings timestamp",
			statements: []string{`UPDATE app_settings SET updated_at=1 WHERE id=1`},
		},
		{
			name:       "vault organization",
			statements: []string{`UPDATE library_organization SET revision=1,favorites_json='["job:file"]',collections_json='[]' WHERE id=1`},
		},
		{
			name:       "item exclusions",
			statements: []string{`INSERT INTO library_item_exclusions(source_job_id,file_id,removed_at) VALUES('job','file',1)`},
		},
		{
			name:       "corrupt records",
			statements: []string{`INSERT INTO corrupt_records(detected_at,source_table,source_column,record_key,error,action,raw_value) VALUES(1,'jobs','title','job','broken','preserve','bad')`},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			legacy := migrationLegacySource(t)
			target := migrationDestination(t, test.statements...)
			err := migrateLegacyData(legacy, target)
			if err == nil || !strings.Contains(err.Error(), "already contains user data") {
				t.Fatalf("migration error = %v, want user data refusal", err)
			}
			if _, statErr := os.Stat(filepath.Join(target, "state.db")); statErr != nil {
				t.Fatalf("refused destination was modified: %v", statErr)
			}
		})
	}
}

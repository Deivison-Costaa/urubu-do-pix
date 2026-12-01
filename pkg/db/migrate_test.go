package db

import (
	"testing"
	"testing/fstest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLoadMigrationsOrdersLexically(t *testing.T) {
	fsys := fstest.MapFS{
		"0010_late.sql":   {Data: []byte("SELECT 10;")},
		"0002_second.sql": {Data: []byte("SELECT 2;")},
		"0001_first.sql":  {Data: []byte("SELECT 1;")},
		"README.md":       {Data: []byte("ignorado")},
		"sub/0003_x.sql":  {Data: []byte("SELECT 3;")}, // subdiretório não entra
	}
	got, err := loadMigrations(fsys)
	require.NoError(t, err)
	require.Len(t, got, 3)
	assert.Equal(t, []string{"0001_first", "0002_second", "0010_late"},
		[]string{got[0].version, got[1].version, got[2].version})
	assert.Equal(t, "SELECT 1;", got[0].sql)
}

func TestLoadMigrationsEmptyFS(t *testing.T) {
	got, err := loadMigrations(fstest.MapFS{})
	require.NoError(t, err)
	assert.Empty(t, got)
}

func TestLoadMigrationsRejectsInvalidNames(t *testing.T) {
	for _, name := range []string{"init.sql", "1_init.sql", "001_init.sql", "0001.sql", "00a1_init.sql", "00001_init.sql"} {
		t.Run(name, func(t *testing.T) {
			_, err := loadMigrations(fstest.MapFS{name: {Data: []byte("SELECT 1;")}})
			require.Error(t, err)
			assert.Contains(t, err.Error(), name)
		})
	}
}

func TestLoadMigrationsRejectsDuplicateNumber(t *testing.T) {
	_, err := loadMigrations(fstest.MapFS{
		"0001_a.sql": {Data: []byte("SELECT 1;")},
		"0001_b.sql": {Data: []byte("SELECT 2;")},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "duplicate migration number 0001")
}

func TestLoadMigrationsRejectsEmptyFile(t *testing.T) {
	_, err := loadMigrations(fstest.MapFS{"0001_a.sql": {Data: []byte("  \n")}})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "empty migration")
}

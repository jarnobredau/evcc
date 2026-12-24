package settings

import (
	"path/filepath"
	"testing"

	"github.com/evcc-io/evcc/db"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestDurableFlagSync(t *testing.T) {
	require.NoError(t, db.NewInstance("sqlite", filepath.Join(t.TempDir(), "evcc.db")))
	t.Cleanup(func() {
		require.NoError(t, db.Close())
		db.Instance = nil
	})
	pool, err := db.Instance.DB()
	require.NoError(t, err)
	pool.SetMaxOpenConns(1)

	var syncLevels []int
	recordSync := func(tx *gorm.DB) {
		var level int
		if err := tx.Session(&gorm.Session{NewDB: true}).Raw("PRAGMA synchronous").Row().Scan(&level); err != nil {
			t.Error(err)
		}
		syncLevels = append(syncLevels, level)
	}
	require.NoError(t, db.Instance.Callback().Create().Before("gorm:create").Register("test:sync", recordSync))
	require.NoError(t, db.Instance.Callback().Delete().Before("gorm:delete").Register("test:sync", recordSync))

	for _, active := range []bool{true, false} {
		require.NoError(t, SetDurableFlag("override", active))
		recordSync(db.Instance)
	}
	assert.Equal(t, []int{2, 1, 2, 1}, syncLevels, "FULL during each write, NORMAL after returning the connection")
}

// TestPersistClearsDirty guards against clearing the flag on a range copy, which
// would re-save every setting ever changed on each subsequent Persist.
func TestPersistClearsDirty(t *testing.T) {
	require.NoError(t, db.NewInstance("sqlite", ":memory:"))
	t.Cleanup(func() { db.Instance = nil })

	SetString("persisted", "foo")
	require.NoError(t, Persist())

	mu.RLock()
	defer mu.RUnlock()

	for _, s := range settings {
		assert.False(t, s.dirty, "setting %s still dirty after persist", s.Key)
	}
}

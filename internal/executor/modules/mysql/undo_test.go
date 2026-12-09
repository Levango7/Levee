package mysql

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nexus/levee/internal/executor"
)

const undoBefore = "CREATE TABLE `t` (\n" +
	"  `id` int NOT NULL AUTO_INCREMENT,\n" +
	"  `name` varchar(64) NOT NULL,\n" +
	"  PRIMARY KEY (`id`)\n" +
	") ENGINE=InnoDB DEFAULT CHARSET=utf8mb4"

// undoAfter adds `age`, drops `name`, and adds an index on `age`.
const undoAfter = "CREATE TABLE `t` (\n" +
	"  `id` int NOT NULL AUTO_INCREMENT,\n" +
	"  `age` int NOT NULL,\n" +
	"  PRIMARY KEY (`id`),\n" +
	"  KEY `idx_age` (`age`)\n" +
	") ENGINE=InnoDB DEFAULT CHARSET=utf8mb4"

func TestGenerateUndoAddDropColumnAndIndex(t *testing.T) {
	alters, err := GenerateUndo(undoBefore, undoAfter)
	require.NoError(t, err)
	require.Len(t, alters, 3)
	// Drops first (age was added), then adds (name was dropped), then
	// index drops (idx_age was added). Column definitions are rendered
	// by the vendored sqlparser (lowercase, unquoted identifiers) —
	// valid MySQL; the DROP COLUMN name is backtick-quoted.
	assert.Equal(t, "ALTER TABLE `t` DROP COLUMN `age`", alters[0])
	assert.Equal(t, "ALTER TABLE `t` ADD COLUMN name varchar(64) not null", alters[1])
	assert.Equal(t, "ALTER TABLE `t` DROP INDEX `idx_age`", alters[2])
}

func TestGenerateUndoModifyColumn(t *testing.T) {
	before := "CREATE TABLE `t` (\n  `id` int NOT NULL,\n  `note` varchar(64) NOT NULL,\n  PRIMARY KEY (`id`)\n) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4"
	after := "CREATE TABLE `t` (\n  `id` int NOT NULL,\n  `note` text NOT NULL,\n  PRIMARY KEY (`id`)\n) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4"
	alters, err := GenerateUndo(before, after)
	require.NoError(t, err)
	require.Len(t, alters, 1)
	assert.Equal(t, "ALTER TABLE `t` MODIFY COLUMN note varchar(64) not null", alters[0])
}

func TestGenerateUndoAddIndexRevertsToDropThenAdd(t *testing.T) {
	before := "CREATE TABLE `t` (\n  `id` int NOT NULL,\n  `a` int NOT NULL,\n  PRIMARY KEY (`id`),\n  KEY `idx_a` (`a`)\n) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4"
	after := "CREATE TABLE `t` (\n  `id` int NOT NULL,\n  `a` int NOT NULL,\n  PRIMARY KEY (`id`),\n  KEY `idx_b` (`a`)\n) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4"
	alters, err := GenerateUndo(before, after)
	require.NoError(t, err)
	// idx_b was added (drop it), idx_a was dropped (re-add it).
	assert.Contains(t, alters, "ALTER TABLE `t` DROP INDEX `idx_b`")
	assert.Contains(t, alters, "ALTER TABLE `t` ADD key idx_a (a)")
}

func TestGenerateUndoNoChangeIsEmpty(t *testing.T) {
	alters, err := GenerateUndo(undoBefore, undoBefore)
	require.NoError(t, err)
	assert.Empty(t, alters)
}

func TestGenerateUndoDifferentTablesRefused(t *testing.T) {
	after := strings.Replace(undoAfter, "`t`", "`u`", -1)
	_, err := GenerateUndo(undoBefore, after)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "different tables")
}

func TestGenerateUndoForeignKeyChangeRefused(t *testing.T) {
	before := "CREATE TABLE `t` (\n  `id` int NOT NULL,\n  PRIMARY KEY (`id`)\n) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4"
	after := "CREATE TABLE `t` (\n  `id` int NOT NULL,\n  `pid` int NOT NULL,\n  PRIMARY KEY (`id`),\n  CONSTRAINT `fk_t` FOREIGN KEY (`pid`) REFERENCES `p` (`id`)\n) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4"
	_, err := GenerateUndo(before, after)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "foreign-key changes are not invertible")
}

func TestGenerateUndoTableOptionChangeRefused(t *testing.T) {
	after := strings.Replace(undoAfter, "ENGINE=InnoDB", "ENGINE=MyISAM", 1)
	_, err := GenerateUndo(undoBefore, after)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "table options changed")
}

func TestGenerateUndoColumnReorderRefused(t *testing.T) {
	before := "CREATE TABLE `t` (\n  `a` int NOT NULL,\n  `b` int NOT NULL,\n  PRIMARY KEY (`a`)\n) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4"
	after := "CREATE TABLE `t` (\n  `b` int NOT NULL,\n  `a` int NOT NULL,\n  PRIMARY KEY (`a`)\n) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4"
	_, err := GenerateUndo(before, after)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "column order changed")
}

func TestGenerateUndoUnparseableRefused(t *testing.T) {
	_, err := GenerateUndo("CREATE TABLE t (id INT", undoAfter)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "before snapshot")
}

func TestSchemaUndoActionIsPureAndFailClosed(t *testing.T) {
	m := New()
	out, err := m.schemaUndo(moduleInput(map[string]any{
		"before": undoBefore,
		"after":  undoAfter,
	}))
	require.NoError(t, err)
	assert.Equal(t, 0, out.ExitCode)
	assert.False(t, out.Changed, "schema_undo mutates nothing")
	assert.Contains(t, out.Stdout, "ALTER TABLE `t` DROP COLUMN `age`;")

	_, err = m.schemaUndo(moduleInput(map[string]any{
		"before": undoBefore,
		"after":  "CREATE TABLE `u` (id INT)",
	}))
	require.Error(t, err)
}

func TestSchemaUndoActionRequiresBeforeAndAfter(t *testing.T) {
	m := New()
	_, err := m.schemaUndo(moduleInput(map[string]any{"before": undoBefore}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "after")
}

// moduleInput builds a minimal executor.ModuleInput for tests that
// do not touch a channel.
func moduleInput(args map[string]any) executor.ModuleInput {
	return executor.ModuleInput{Args: args}
}

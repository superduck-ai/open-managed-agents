package migrations

import (
	"os"
	"strings"
	"testing"

	"github.com/pressly/goose/v3"
)

func TestMigrationVersionsAreUnique(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("读取迁移目录失败：%v", err)
	}

	filesByVersion := make(map[int64]string, len(entries))
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".sql") {
			continue
		}

		version, err := goose.NumericComponent(name)
		if err != nil {
			t.Errorf("迁移文件 %s 的版本无效，文件名应为 <正整数>_<变更说明>.sql：%v", name, err)
			continue
		}
		if existing, found := filesByVersion[version]; found {
			t.Errorf("迁移版本 %d 重复：%s 和 %s。请给本次新增的迁移分配未使用的版本号。", version, existing, name)
			continue
		}
		filesByVersion[version] = name
	}
}

package keys

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// 测试专用后端：与 v0.2.24 以前的「文件后端」同语义（生产后端是 config 密文块，
// 由 config/config_test.go 与 cmd 侧测试覆盖）。保留文件形态是为了让行级语义
// 测试（保留注释/空行/停用行）继续跑在最直白的载体上。
func parseFile(path string) (*Pool, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return ParseRows(b)
}

func newFileEditor(t *testing.T, path string) *Editor {
	t.Helper()
	return NewEditor(func() ([]byte, error) {
		b, err := os.ReadFile(path)
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return b, err
	}, func(b []byte) error {
		os.MkdirAll(filepath.Dir(path), 0o755)
		return os.WriteFile(path, b, 0o600)
	})
}

// parseRowsFile 给跨包测试用：文件里的行集合 → 池（老测试的入口形态）。
func parseRowsFile(path string) (*Pool, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return ParseRows(b)
}

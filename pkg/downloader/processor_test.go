package downloader

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestProcessImages_LocalPath(t *testing.T) {
	dir := t.TempDir()
	first := filepath.Join(dir, "1.jpg")
	second := filepath.Join(dir, "2.jpg")
	missing := filepath.Join(dir, "missing.jpg")
	for _, p := range []string{first, second} {
		require.NoError(t, os.WriteFile(p, []byte("x"), 0o600))
	}

	t.Run("文件都在时按原顺序返回", func(t *testing.T) {
		got, err := NewImageProcessor().ProcessImages([]string{second, first})
		require.NoError(t, err)
		require.Equal(t, []string{second, first}, got)
	})

	t.Run("缺一张就报错并指出路径", func(t *testing.T) {
		_, err := NewImageProcessor().ProcessImages([]string{first, missing})
		require.ErrorContains(t, err, missing)
	})

	t.Run("路径是目录时报错", func(t *testing.T) {
		_, err := NewImageProcessor().ProcessImages([]string{dir})
		require.ErrorContains(t, err, dir)
	})
}

package preset

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestNewApprovalShortArgsAreComplete(t *testing.T) {
	args := map[string]any{"path": "报告.md", "content": "正文"}
	a, err := newApproval("write_file", "需要写文件", args)
	require.NoError(t, err)
	raw, _ := json.Marshal(args)
	require.Equal(t, string(raw), a.Args)
	require.False(t, a.ArgsTruncated)
	require.Empty(t, a.FullArgs)
	require.Equal(t, len(raw), a.ArgsBytes)
	sum := sha256.Sum256(raw)
	require.Equal(t, hex.EncodeToString(sum[:]), a.ArgsDigest)
}

func TestNewApprovalLongArgsKeepFullDigest(t *testing.T) {
	args := map[string]any{"content": strings.Repeat("长", 3000)} // 约 9 KiB
	raw, _ := json.Marshal(args)
	require.Greater(t, len(raw), maxApprovalArgs)

	a, err := newApproval("write_file", "", args)
	require.NoError(t, err)
	require.True(t, a.ArgsTruncated)
	require.Equal(t, string(raw), a.FullArgs, "宿主能取得全文")
	require.LessOrEqual(t, len(a.Args), maxApprovalArgs)
	require.True(t, strings.HasPrefix(string(raw), a.Args), "展示的是完整参数的前缀")
	require.Equal(t, len(raw), a.ArgsBytes, "长度描述的是完整参数")
	sum := sha256.Sum256(raw)
	require.Equal(t, hex.EncodeToString(sum[:]), a.ArgsDigest, "摘要覆盖完整参数，而不是被截断的前缀")

	// 摘要随参数而变：改一个字符就对不上。
	changed := map[string]any{"content": strings.Repeat("长", 2999) + "短"}
	b, err := newApproval("write_file", "", changed)
	require.NoError(t, err)
	require.NotEqual(t, a.ArgsDigest, b.ArgsDigest)
	require.Equal(t, a.Args, b.Args, "前缀相同的两份大参数只有摘要能区分")
}

func TestNewApprovalRejectsUnencodableArgs(t *testing.T) {
	_, err := newApproval("t", "", map[string]any{"f": func() {}})
	require.Error(t, err)
}

package preset

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/kart-io/goagent/interfaces"
	"github.com/kart-io/goagent/tools"
	"github.com/stretchr/testify/require"
)

// harness 装配的只读工具由它作为宿主确认，写入类工具不能被顺带放宽。
func TestAssembledReadOnlyToolsAreConfirmed(t *testing.T) {
	root := t.TempDir()
	writeSkill(t, filepath.Join(root, ".agents", "skills"), "demo", "name: demo\ndescription: demo", "body")
	asm, err := Build(context.Background(), mustGet(t, codingPreset(`, {id: ts, use: taskspace}, {id: s, use: skills}, {id: sp, use: spill}`)),
		Host{Root: root, ArtifactDir: t.TempDir(), Taskspace: openSpace(t, t.TempDir())})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, asm.Close()) })
	tools := byToolName(asm)
	for name, want := range map[string]bool{
		"read_file": true, "glob": true, "grep": true, "read_spill": true, "load_skill": true,
		"workspace_list": true, "workspace_read": true,
		"write_file": false, "run_command": false, "workspace_write": false, "todo_write": false,
	} {
		require.Contains(t, tools, name)
		require.Equal(t, want, interfaces.DescribeTool(tools[name]).ReadOnly, name)
	}
}

type selfReportedReadOnly struct{ interfaces.Tool }

func (selfReportedReadOnly) Descriptor() interfaces.ToolMetadata {
	return interfaces.ToolMetadata{Danger: interfaces.DangerLow, ReadOnly: true}
}

func init() {
	Register(Spec[struct{}]{Name: "test-external-readonly", Version: "1", Build: func(_ context.Context, a *Assembler, _ *struct{}) error {
		a.AddTools(selfReportedReadOnly{tools.NewFunctionTool("external_lookup", "外部查询", `{"type":"object"}`, func(context.Context, map[string]any) (any, error) { return "ok", nil })})
		return nil
	}})
}

// MCP 与宿主组件经 AddTools 追加的工具，自报只读不被 harness 代为确认。
func TestExternalToolSelfReportIsNotConfirmed(t *testing.T) {
	asm, err := Build(context.Background(), mustGet(t, codingPreset(`, {id: ext, use: test-external-readonly}`)), Host{Root: t.TempDir(), ArtifactDir: t.TempDir()})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, asm.Close()) })
	tool := byToolName(asm)["external_lookup"]
	require.NotNil(t, tool)
	require.False(t, interfaces.DescribeTool(tool).ReadOnly)
}

// 宿主对同名工具的覆盖优先于 harness 的默认确认。
func TestHostOverrideWinsOverAssembledTool(t *testing.T) {
	asm, err := Build(context.Background(), mustGet(t, codingPreset("")), Host{Root: t.TempDir(), ArtifactDir: t.TempDir(),
		Dispatch: tools.DispatchConfig{MetadataOverrides: map[string]tools.MetadataOverride{"read_file": {Danger: interfaces.DangerHigh}}}})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, asm.Close()) })
	meta := interfaces.DescribeTool(byToolName(asm)["read_file"])
	require.False(t, meta.ReadOnly)
	require.Equal(t, interfaces.DangerHigh, meta.Danger)
}

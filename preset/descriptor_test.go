package preset

import (
	"context"
	"testing"
	"time"

	"github.com/kart-io/goagent/interfaces"
	"github.com/kart-io/goagent/tools"
	"github.com/stretchr/testify/require"
)

type describedStub struct {
	*tools.BaseTool
	meta interfaces.ToolMetadata
}

func (t describedStub) Descriptor() interfaces.ToolMetadata { return t.meta }

func TestPlanningEscalationToolDescriptor(t *testing.T) {
	base := tools.NewBaseTool("run_command", "run", `{"type":"object"}`, func(context.Context, *interfaces.ToolInput) (*interfaces.ToolOutput, error) { return nil, nil })
	cases := []struct {
		name   string
		inner  interfaces.Tool
		expect interfaces.ToolMetadata
	}{
		{
			name:   "转发原工具元数据并在意图版本后追加升级版本",
			inner:  describedStub{base, interfaces.ToolMetadata{IntentVersion: "v2", Timeout: time.Minute, Danger: interfaces.DangerHigh, ReadOnly: true}},
			expect: interfaces.ToolMetadata{IntentVersion: "v2/planning-native-approval-v1", Timeout: time.Minute, Danger: interfaces.DangerHigh, ReadOnly: true},
		},
		{
			name:   "原工具无意图版本时只用升级版本",
			inner:  describedStub{base, interfaces.ToolMetadata{Timeout: time.Second}},
			expect: interfaces.ToolMetadata{IntentVersion: "planning-native-approval-v1", Timeout: time.Second},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.expect, interfaces.DescribeTool(planningEscalationTool{tc.inner}))
		})
	}
}

func TestSubagentToolDescriptorTimeout(t *testing.T) {
	cases := []struct {
		name    string
		timeout time.Duration
	}{
		{name: "声明配置的超时", timeout: 3 * time.Minute},
		{name: "未配置时沿用 Dispatcher 默认", timeout: 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tool := &subagentTool{name: "helper", timeout: tc.timeout}
			require.Equal(t, tc.timeout, interfaces.DescribeTool(tool).Timeout)
			require.Equal(t, tc.timeout, interfaces.DescribeTool(resumableSubagentTool{tool}).Timeout)
		})
	}
}

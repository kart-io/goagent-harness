package preset

import (
	"context"
	"errors"
	"io"
	"testing"

	"github.com/kart-io/goagent/builder/contextpolicy"
	"github.com/kart-io/goagent/llm"

	shared "github.com/kart-io/goagent/constants"
	"github.com/stretchr/testify/require"
)

// This client implements only the streaming contract used by real providers.
type summaryStreamClient func(context.Context, *llm.CompletionRequest) (<-chan *llm.StreamChunk, error)

func (s summaryStreamClient) CompleteStream(ctx context.Context, req *llm.CompletionRequest) (<-chan *llm.StreamChunk, error) {
	return s(ctx, req)
}
func (summaryStreamClient) Provider() shared.Provider { return shared.ProviderCustom }

// 被压缩的区间是 old history 与 old answer，old history 作为用户原话保留。
var streamHistory = []llm.Message{llm.UserMessage("old history"), {Role: "assistant", Content: "old answer"}, llm.UserMessage("new input")}

func TestCompactionCollectsSummaryStream(t *testing.T) {
	var streamCtx context.Context
	model := summaryStreamClient(func(ctx context.Context, req *llm.CompletionRequest) (<-chan *llm.StreamChunk, error) {
		streamCtx = ctx
		require.Len(t, req.Messages, 2)
		require.Contains(t, req.Messages[1].Content, "old answer")
		ch := make(chan *llm.StreamChunk, 3)
		ch <- &llm.StreamChunk{Delta: "sum"}
		ch <- &llm.StreamChunk{Delta: "mary"}
		ch <- &llm.StreamChunk{Done: true, FinishReason: "stop"}
		close(ch)
		return ch, nil
	})
	out := recoverOK(t, newCompaction(t, model), streamHistory)
	require.Equal(t, []llm.Message{llm.UserMessage(contextpolicy.SummaryPrefix + "summary"), streamHistory[0], streamHistory[2]}, out)
	require.ErrorIs(t, streamCtx.Err(), context.Canceled, "the summary stream is released after completion")
}

// 流式摘要失败时退化为省略说明，保留用户原话与最新输入；说明里不出现供应方的错误原文。
func TestCompactionStreamFailuresFallBack(t *testing.T) {
	sentinel := errors.New("summary failed at host-7")
	for _, tc := range []struct {
		name       string
		chunks     []*llm.StreamChunk
		requestErr error
		want       error
	}{
		{name: "request error", requestErr: sentinel, want: sentinel},
		{name: "stream error", chunks: []*llm.StreamChunk{{Delta: "partial"}, {Error: sentinel}}, want: sentinel},
		{name: "missing terminal", chunks: []*llm.StreamChunk{{Delta: "partial"}}, want: io.ErrUnexpectedEOF},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cp := newCompaction(t, summaryStreamClient(func(context.Context, *llm.CompletionRequest) (<-chan *llm.StreamChunk, error) {
				ch := make(chan *llm.StreamChunk, len(tc.chunks))
				for _, chunk := range tc.chunks {
					ch <- chunk
				}
				close(ch)
				return ch, tc.requestErr
			}))
			out := recoverOK(t, cp, streamHistory)
			require.Len(t, out, 3)
			require.Contains(t, out[0].Content, "摘要生成失败")
			require.NotContains(t, out[0].Content, tc.want.Error())
			require.NotContains(t, out[0].Content, "partial")
			require.Equal(t, streamHistory[0], out[1])
			require.Equal(t, streamHistory[2], out[2])
		})
	}
}

func TestCompactionCancelsOpenSummaryStream(t *testing.T) {
	entered := make(chan context.Context, 1)
	cp := newCompaction(t, summaryStreamClient(func(ctx context.Context, _ *llm.CompletionRequest) (<-chan *llm.StreamChunk, error) {
		entered <- ctx
		return make(chan *llm.StreamChunk), nil
	}))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, _, err := cp.Recover(ctx, streamHistory)
		done <- err
	}()
	streamCtx := <-entered
	cancel()
	require.ErrorIs(t, <-done, context.Canceled)
	require.ErrorIs(t, streamCtx.Err(), context.Canceled)
}

package chat

import (
	"context"
	"strings"

	"github.com/daybeam/vortex/core/stream"
	"github.com/daybeam/vortex/providers"
)

func (h *ChatHarness) streamTurn(ctx context.Context, req providers.CompleteRequest, finalText *strings.Builder, emit func(ChatEvent) error) (*providers.ProviderResponse, error) {
	chunkDetector := stream.NewStreamChunkDetector()
	thinkExtractor := &thinkingExtractor{}
	var speechMode *SpeechMode
	if h.SpeechModeEnabled {
		speechMode = NewSpeechMode(true)
	}
	resp, err := h.Provider.StreamComplete(ctx, req, func(chunk string) error {
		if chunk != "" {
			if e := chunkDetector.Check(chunk); e != nil {
				return e
			}
			content, thinking := thinkExtractor.Process(chunk)
			if content != "" {
				finalText.WriteString(content)
				if e := emit(ChatEvent{Type: "delta", Data: content}); e != nil {
					return e
				}
				if speechMode != nil {
					for _, s := range speechMode.ProcessDelta(content) {
						ev := ChatEvent{Type: EvSpeech, Data: s, Meta: map[string]any{
							"text":          s,
							"interruptible": true,
						}}
						if e := emit(ev); e != nil {
							return e
						}
						if h.AudioSink != nil {
							h.AudioSink.Render(ctx, ev)
						}
					}
				}
			}
			if thinking != "" {
				if e := emit(ChatEvent{Type: "thinking", Data: thinking}); e != nil {
					return e
				}
			}
		}
		return nil
	})
	if resp != nil {
		content, thinking := thinkExtractor.Flush()
		if content != "" {
			finalText.WriteString(content)
			emit(ChatEvent{Type: "delta", Data: content})
			if speechMode != nil {
				for _, s := range speechMode.ProcessDelta(content) {
					ev := ChatEvent{Type: EvSpeech, Data: s, Meta: map[string]any{
						"text":          s,
						"interruptible": true,
					}}
					emit(ev)
					if h.AudioSink != nil {
						h.AudioSink.Render(ctx, ev)
					}
				}
			}
		}
		if thinking != "" {
			emit(ChatEvent{Type: "thinking", Data: thinking})
		}
		if speechMode != nil {
			for _, s := range speechMode.Flush() {
				ev := ChatEvent{Type: EvSpeech, Data: s, Meta: map[string]any{
					"text":          s,
					"interruptible": true,
				}}
				emit(ev)
				if h.AudioSink != nil {
					h.AudioSink.Render(ctx, ev)
				}
			}
		}
	}
	return resp, err
}

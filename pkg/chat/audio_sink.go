package chat

import "context"

type AudioSink struct{}

func (s *AudioSink) Render(ctx context.Context, ev ChatEvent) {}

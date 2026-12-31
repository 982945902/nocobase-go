package host

import (
	"slices"
	"testing"
)

func TestAgentEventSubscriptions(t *testing.T) {
	var b, other EventBus
	var got []string
	var stop func()
	release := b.OnAny(func(e Event) { got = append(got, e.Type); stop() })
	b.On("notice", func(Event) { panic("listener failure") })
	stop = b.On("notice", func(e Event) { got = append(got, e.Notice.Type) })
	other.Emit(Event{Type: "notice"})
	e := Event{Type: "notice", Notice: &Notice{Type: "runner_quota"}}
	b.Emit(e)
	b.Emit(e)
	release()
	release()
	b.Emit(Event{Type: "notice.cleared"})
	if !slices.Equal(got, []string{"notice", "runner_quota", "notice"}) || b.Listening("notice.cleared") {
		t.Fatal("unexpected listener order or leaked registration", got)
	}
}

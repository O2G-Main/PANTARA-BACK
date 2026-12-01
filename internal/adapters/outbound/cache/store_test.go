package cache

import (
	"context"
	"testing"
	"time"

	"github.com/Orang2-BU/pantara-back/internal/application/port"
)

func TestEventBrokerPublishSubscribe(t *testing.T) {
	b := NewEventBroker("")
	defer func() { _ = b.Close() }()

	ch1, unsub1 := b.Subscribe("org-1")
	ch2, unsub2 := b.Subscribe("org-2")
	defer unsub1()
	defer unsub2()

	b.Publish(context.Background(), port.Event{OrganizationID: "org-1", Type: "task_updated", TaskID: "TGS-0001"})

	select {
	case evt := <-ch1:
		if evt.Type != "task_updated" || evt.TaskID != "TGS-0001" {
			t.Fatalf("unexpected event: %+v", evt)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for org-1 event")
	}

	select {
	case unexpected := <-ch2:
		t.Fatalf("cross-tenant leak to org-2: %+v", unexpected)
	default:
	}
}

func TestMemoryRateLimitFixedWindow(t *testing.T) {
	s := NewSecurityStore("")
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		ok, err := s.AllowRate(ctx, "user-1", 3, 200*time.Millisecond)
		if err != nil || !ok {
			t.Fatalf("attempt %d expected allowed, got ok=%v err=%v", i, ok, err)
		}
	}
	ok, _ := s.AllowRate(ctx, "user-1", 3, 200*time.Millisecond)
	if ok {
		t.Fatal("4th attempt expected rate limited")
	}
	time.Sleep(220 * time.Millisecond)
	ok, _ = s.AllowRate(ctx, "user-1", 3, 200*time.Millisecond)
	if !ok {
		t.Fatal("expected fixed window to reset after 220ms")
	}
}

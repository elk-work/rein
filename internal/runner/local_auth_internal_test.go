package runner

import (
	"context"
	"github.com/elk-work/rein/internal/adapter"
	"github.com/elk-work/rein/internal/adapter/fake"
	"github.com/elk-work/rein/internal/config"
	"testing"
	"time"
)

func TestAPIQueueDoesNotReadOrRestoreLoginHeadroom(t *testing.T) {
	t.Setenv("REIN_HOME", t.TempDir())
	reader := fake.NewReader(func(context.Context) (*adapter.RateLimit, error) {
		t.Error("read subscription on key queue")
		return nil, nil
	})
	reader.Kind = "test-auth-headroom"
	if err := adapter.Register(reader); err != nil {
		t.Fatal(err)
	}
	defer adapter.Unregister(reader.Kind)
	qr := &queueRunner{q: config.Queue{Name: "queue", AgentKind: reader.Kind}, r: &Runner{opts: Options{StateDir: t.TempDir(), Config: config.Config{}}}}
	loginPath := qr.subscriptionPath()
	qr.saveSubscription(persistedSubscription{Until: time.Now().Add(time.Hour), Reason: "login exhausted"})
	qr.q.Auth = "api_key"
	if qr.subscriptionPath() == loginPath {
		t.Fatal("key shares login hold")
	}
	qr.loadSubscription()
	if !qr.headroom().until.IsZero() {
		t.Fatal("restored subscription hold")
	}
	qr.refreshHeadroom(context.Background())
	if qr.awaitsHeadroomRead() {
		t.Fatal("waiting on subscription reader")
	}
}

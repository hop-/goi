package broker_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/hop-/goi/internal/broker"
	"github.com/hop-/goi/internal/store/memory"
	"github.com/hop-/goi/internal/testutil"
)

type authCall struct {
	p broker.Principal
	a broker.Action
	r broker.Resource
}

// fakeAuth records every Authorize call and denies them all when deny is
// set.
type fakeAuth struct {
	deny bool

	mu    sync.Mutex
	calls []authCall
}

func (f *fakeAuth) Authorize(_ context.Context, p broker.Principal, a broker.Action, r broker.Resource) error {
	f.mu.Lock()
	f.calls = append(f.calls, authCall{p, a, r})
	f.mu.Unlock()
	if f.deny {
		return fmt.Errorf("token %q may not %s: %w", p.AuthToken, a, broker.ErrPermissionDenied)
	}
	return nil
}

func (f *fakeAuth) take() []authCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	c := f.calls
	f.calls = nil
	return c
}

// authCases calls every public request method once with valid arguments.
func authCases() []struct {
	name   string
	action broker.Action
	res    broker.Resource
	call   func(ctx context.Context, b *broker.Broker) error
} {
	topic := broker.Resource{Topic: "t"}
	group := broker.Resource{Topic: "t", Group: "g"}
	return []struct {
		name   string
		action broker.Action
		res    broker.Resource
		call   func(ctx context.Context, b *broker.Broker) error
	}{
		{"Publish", broker.ActionPublish, topic, func(ctx context.Context, b *broker.Broker) error {
			_, err := b.Publish(ctx, "t", []broker.NewMessage{{Payload: []byte("x")}})
			return err
		}},
		{"Fetch", broker.ActionConsume, group, func(ctx context.Context, b *broker.Broker) error {
			_, err := b.Fetch(ctx, broker.FetchRequest{Topic: "t", Group: "g"})
			return err
		}},
		{"Ack", broker.ActionConsume, group, func(ctx context.Context, b *broker.Broker) error {
			_, err := b.Ack(ctx, "t", "g", broker.AnyAttempt(1))
			return err
		}},
		{"Nack", broker.ActionConsume, group, func(ctx context.Context, b *broker.Broker) error {
			_, err := b.Nack(ctx, broker.NackRequest{Topic: "t", Group: "g", Items: broker.AnyAttempt(1)})
			return err
		}},
		{"Extend", broker.ActionConsume, group, func(ctx context.Context, b *broker.Broker) error {
			_, err := b.Extend(ctx, "t", "g", broker.AnyAttempt(1))
			return err
		}},
		{"ReleaseDeliveries", broker.ActionConsume, group, func(ctx context.Context, b *broker.Broker) error {
			_, _, err := b.ReleaseDeliveries(ctx, "t", "g", []broker.AckItem{{Offset: 1, DeliveryCount: 1}})
			return err
		}},
		{"Peek", broker.ActionRead, topic, func(ctx context.Context, b *broker.Broker) error {
			_, err := b.Peek(ctx, "t", 0, 1, 0)
			return err
		}},
		{"ListTopics", broker.ActionRead, broker.Resource{}, func(ctx context.Context, b *broker.Broker) error {
			_, err := b.ListTopics(ctx)
			return err
		}},
		{"TopicStats", broker.ActionRead, topic, func(ctx context.Context, b *broker.Broker) error {
			_, err := b.TopicStats(ctx, "t")
			return err
		}},
		{"ListGroups", broker.ActionRead, topic, func(ctx context.Context, b *broker.Broker) error {
			_, err := b.ListGroups(ctx, "t")
			return err
		}},
		{"GroupStats", broker.ActionRead, group, func(ctx context.Context, b *broker.Broker) error {
			_, err := b.GroupStats(ctx, "t", "g")
			return err
		}},
		{"CreateTopic", broker.ActionAdmin, broker.Resource{Topic: "t2"}, func(ctx context.Context, b *broker.Broker) error {
			_, err := b.CreateTopic(ctx, "t2", broker.SettingsUpdate{})
			return err
		}},
		{"UpdateTopic", broker.ActionAdmin, topic, func(ctx context.Context, b *broker.Broker) error {
			_, err := b.UpdateTopic(ctx, "t", broker.SettingsUpdate{})
			return err
		}},
		{"PurgeTopic", broker.ActionAdmin, topic, func(ctx context.Context, b *broker.Broker) error {
			return b.PurgeTopic(ctx, "t")
		}},
		{"ResetGroup", broker.ActionAdmin, group, func(ctx context.Context, b *broker.Broker) error {
			_, err := b.ResetGroup(ctx, "t", "g", broker.ResetTarget{})
			return err
		}},
		{"ReplayDLQ", broker.ActionAdmin, topic, func(ctx context.Context, b *broker.Broker) error {
			_, err := b.ReplayDLQ(ctx, "t", 1)
			return err
		}},
		{"DeleteGroup", broker.ActionAdmin, group, func(ctx context.Context, b *broker.Broker) error {
			return b.DeleteGroup(ctx, "t", "g")
		}},
		{"DeleteTopic", broker.ActionAdmin, topic, func(ctx context.Context, b *broker.Broker) error {
			return b.DeleteTopic(ctx, "t")
		}},
	}
}

// AC-10: a denying authorizer makes every public request method fail with
// permission_denied before anything reaches the store, and each method asks
// with its action and resource and the principal from the context.
func TestAC10DenyingAuthorizer(t *testing.T) {
	spy := &spyStore{Store: memory.New()}
	auth := &fakeAuth{deny: true}
	b, err := broker.New(spy, testutil.NewFakeClock(t0), auth, testOptions())
	if err != nil {
		t.Fatal(err)
	}
	p := broker.Principal{AuthToken: "secret", Name: "client@1.2.3.4"}
	ctx := broker.WithPrincipal(context.Background(), p)
	for _, tc := range authCases() {
		t.Run(tc.name, func(t *testing.T) {
			before := spy.calls.Load()
			err := tc.call(ctx, b)
			if !errors.Is(err, broker.ErrPermissionDenied) || broker.Code(err) != broker.CodePermissionDenied {
				t.Errorf("err = %v (code %q), want permission_denied", err, broker.Code(err))
			}
			if n := spy.calls.Load() - before; n != 0 {
				t.Errorf("%d store calls after a denial", n)
			}
			calls := auth.take()
			if len(calls) != 1 {
				t.Fatalf("%d Authorize calls, want 1", len(calls))
			}
			want := authCall{p, tc.action, tc.res}
			if calls[0] != want {
				t.Errorf("Authorize(%+v), want %+v", calls[0], want)
			}
		})
	}
	if broker.TopicStates(b) != 0 {
		t.Errorf("topic states = %d after denied calls", broker.TopicStates(b))
	}
}

// AC-10: an allowing authorizer is consulted once per call, with the same
// action and resource, and the call goes ahead.
func TestAC10AuthorizerConsultedOnSuccess(t *testing.T) {
	auth := &fakeAuth{}
	b, err := broker.New(memory.New(), testutil.NewFakeClock(t0), auth, testOptions())
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background() // no principal: the anonymous one
	for _, tc := range authCases() {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.call(ctx, b)
			if errors.Is(err, broker.ErrPermissionDenied) {
				t.Errorf("err = %v", err)
			}
			calls := auth.take()
			if len(calls) != 1 || calls[0] != (authCall{broker.Principal{}, tc.action, tc.res}) {
				t.Errorf("Authorize calls = %+v", calls)
			}
		})
	}
}

// AC-10: a nil authorizer means AllowAll.
func TestAC10AllowAllDefault(t *testing.T) {
	b, err := broker.New(memory.New(), testutil.NewFakeClock(t0), nil, testOptions())
	if err != nil {
		t.Fatal(err)
	}
	ctx := broker.WithPrincipal(context.Background(), broker.Principal{AuthToken: "anything"})
	for _, tc := range authCases() {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.call(ctx, b); errors.Is(err, broker.ErrPermissionDenied) {
				t.Errorf("err = %v", err)
			}
		})
	}
	if err := (broker.AllowAll{}).Authorize(ctx, broker.Principal{}, broker.ActionAdmin, broker.Resource{}); err != nil {
		t.Errorf("AllowAll.Authorize = %v", err)
	}
}

func TestPrincipalFromContext(t *testing.T) {
	if p := broker.PrincipalFrom(context.Background()); p != (broker.Principal{}) {
		t.Errorf("PrincipalFrom(empty) = %+v", p)
	}
	want := broker.Principal{AuthToken: "tok", Name: "n"}
	if p := broker.PrincipalFrom(broker.WithPrincipal(context.Background(), want)); p != want {
		t.Errorf("PrincipalFrom = %+v", p)
	}
}

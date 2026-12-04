package broker

import "context"

// Test hooks for package broker_test, which can't be an internal test
// because it imports internal/store/memory (an import cycle otherwise).

// TopicStates returns the number of per-topic state entries the broker
// holds (Broker.topics).
func TopicStates(b *Broker) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.topics)
}

// RetainOnce runs one retention pass, as Run does every RetentionInterval.
func RetainOnce(ctx context.Context, b *Broker) { b.retain(ctx) }

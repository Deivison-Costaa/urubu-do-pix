package messaging

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Deivison-Costaa/urubu-do-pix/pkg/contracts"
	"github.com/stretchr/testify/require"
	"github.com/twmb/franz-go/pkg/kerr"
)

func TestTopicSpecNormalize(t *testing.T) {
	got, err := TopicSpec{Name: "pix.orders"}.normalize()
	require.NoError(t, err)
	require.Equal(t, TopicSpec{Name: "pix.orders", Partitions: contracts.DefaultPartitions, ReplicationFactor: 1}, got)

	got, err = TopicSpec{Name: "t", Partitions: 3, ReplicationFactor: 2}.normalize()
	require.NoError(t, err)
	require.Equal(t, TopicSpec{Name: "t", Partitions: 3, ReplicationFactor: 2}, got)

	for _, bad := range []TopicSpec{
		{},
		{Name: "  "},
		{Name: "t", Partitions: -1},
		{Name: "t", ReplicationFactor: -1},
	} {
		_, err := bad.normalize()
		require.Error(t, err, "%+v", bad)
	}
}

func TestEnsureTopicsArguments(t *testing.T) {
	ctx := context.Background()
	require.NoError(t, EnsureTopics(ctx, nil), "sem tópicos não há o que fazer")
	require.Error(t, EnsureTopics(ctx, nil, TopicSpec{Name: "t"}), "sem brokers")
	require.Error(t, EnsureTopics(ctx, []string{"127.0.0.1:1"}, TopicSpec{Name: ""}), "tópico sem nome")
}

func TestEnsureTopicsGivesUpWhenContextExpires(t *testing.T) {
	// Porta fechada: o broker "não subiu". EnsureTopics tenta de novo até o ctx expirar.
	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()

	start := time.Now()
	err := EnsureTopics(ctx, []string{"127.0.0.1:1"}, TopicSpec{Name: "pix.orders"}, TopicSpec{Name: "pix.orders.dlq"})

	require.Error(t, err)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Contains(t, err.Error(), "pix.orders,pix.orders.dlq")
	require.GreaterOrEqual(t, time.Since(start), time.Second, "deve ter insistido até o fim do prazo")
	require.Less(t, time.Since(start), 10*time.Second)
}

func TestIsFatalTopicError(t *testing.T) {
	for _, err := range []error{
		kerr.InvalidTopicException, kerr.InvalidPartitions, kerr.InvalidReplicationFactor,
		kerr.InvalidConfig, kerr.TopicAuthorizationFailed,
	} {
		require.True(t, isFatalTopicError(err), err.Error())
	}
	for _, err := range []error{
		kerr.RequestTimedOut, kerr.NotController, kerr.LeaderNotAvailable, kerr.CoordinatorNotAvailable,
		context.DeadlineExceeded, errors.New("dial tcp 127.0.0.1:19092: connection refused"),
	} {
		require.False(t, isFatalTopicError(err), err.Error())
	}
}

func TestDefaultPartitionsFromEnv(t *testing.T) {
	t.Setenv(EnvPartitions, "")
	if got := DefaultPartitions(); got != contracts.DefaultPartitions {
		t.Fatalf("sem env: got %d", got)
	}
	t.Setenv(EnvPartitions, "48")
	if got := DefaultPartitions(); got != 48 {
		t.Fatalf("com env 48: got %d", got)
	}
	t.Setenv(EnvPartitions, "lixo")
	if got := DefaultPartitions(); got != contracts.DefaultPartitions {
		t.Fatalf("env inválida: got %d", got)
	}
	s, err := TopicSpec{Name: "x"}.normalize()
	if err != nil || s.Partitions != contracts.DefaultPartitions {
		t.Fatalf("normalize: %v %d", err, s.Partitions)
	}
}

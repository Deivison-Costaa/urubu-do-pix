package messaging

import (
	"errors"
	"fmt"
	"testing"

	"github.com/Deivison-Costaa/urubu-do-pix/pkg/contracts"
	"github.com/stretchr/testify/require"
)

func TestPermanent(t *testing.T) {
	base := errors.New("payload is garbage")

	require.Nil(t, Permanent(nil))
	require.False(t, IsPermanent(nil))
	require.False(t, IsPermanent(base))

	perm := Permanent(base)
	require.Error(t, perm)
	require.True(t, IsPermanent(perm))
	require.Equal(t, base.Error(), perm.Error())
	require.ErrorIs(t, perm, base, "o erro original continua acessível")

	// A marca sobrevive a wrapping, e marcar duas vezes não empilha.
	wrapped := fmt.Errorf("handle order: %w", perm)
	require.True(t, IsPermanent(wrapped))
	require.Same(t, perm, Permanent(perm))
}

func TestIsPermanentInvalidEnvelope(t *testing.T) {
	_, err := contracts.UnmarshalEnvelope([]byte(`{"type":"PaymentOrder"}`))
	require.Error(t, err)
	require.True(t, IsPermanent(err), "envelope inválido nunca será processável")
	require.True(t, IsPermanent(fmt.Errorf("decode: %w", err)))
}

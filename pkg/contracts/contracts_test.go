package contracts

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestEndToEndID(t *testing.T) {
	now := time.Date(2026, 10, 8, 22, 30, 0, 0, time.UTC)
	id := NewEndToEndID("00000001", now)
	require.Len(t, id, 32)
	require.True(t, IsEndToEndID(id), id)
	require.Equal(t, "E00000001202610082230", id[:21])
	ispb, ok := ISPBFromEndToEndID(id)
	require.True(t, ok)
	require.Equal(t, "00000001", ispb)
	require.NotEqual(t, id, NewEndToEndID("00000001", now))
	require.False(t, IsEndToEndID("E0000000120261008223"))
}

func TestEnvelopeRoundTrip(t *testing.T) {
	order := PaymentOrder{EndToEndID: NewEndToEndID("00000001", time.Now()), AmountCents: 1234}
	env, err := NewEnvelope(MsgPaymentOrder, order.EndToEndID, "psp-a", order)
	require.NoError(t, err)
	raw, err := env.Marshal()
	require.NoError(t, err)
	got, err := UnmarshalEnvelope(raw)
	require.NoError(t, err)
	var back PaymentOrder
	require.NoError(t, got.Decode(&back))
	require.Equal(t, order.AmountCents, back.AmountCents)

	_, err = UnmarshalEnvelope([]byte(`{"type":"PaymentOrder"}`))
	require.ErrorIs(t, err, ErrInvalidEnvelope)
}

func TestParticipants(t *testing.T) {
	p, ok := ParticipantByService("psp-b")
	require.True(t, ok)
	require.Equal(t, "00000002", p.ISPB)
	_, ok = ParticipantByISPB("99999999")
	require.False(t, ok)
}

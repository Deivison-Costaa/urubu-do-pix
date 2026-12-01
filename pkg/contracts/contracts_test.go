package contracts

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestEnvelopeRoundTrip(t *testing.T) {
	order := PaymentOrder{EndToEndID: "E00000001202610082230a1b2c3d4e5f", AmountCents: 1234}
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

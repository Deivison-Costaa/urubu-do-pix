package antifraude

import (
	"math"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Deivison-Costaa/urubu-do-pix/pkg/contracts"
)

func scoreReq(endToEndID string, cents int64, payee string) contracts.ScoreRequest {
	return contracts.ScoreRequest{
		EndToEndID:  endToEndID,
		PayerISPB:   "00000001",
		PayeeISPB:   payee,
		AmountCents: cents,
	}
}

func TestBaseScoreTable(t *testing.T) {
	cases := []struct {
		name  string
		cents int64
		want  int
	}{
		{"zero", 0, 0},
		{"negativo nao vira NaN", -500, 0},
		{"R$ 10", 1_000, 19},
		{"R$ 100", 10_000, 36},
		{"R$ 1.000", 100_000, 54},
		{"R$ 10.000", 1_000_000, 72},
		{"R$ 100.000", 10_000_000, 90},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, baseScore(tc.cents))
		})
	}
}

func TestScoreIsBasePlusNoiseForSameISPB(t *testing.T) {
	for _, cents := range []int64{1_000, 10_000, 100_000, 1_000_000, 10_000_000} {
		req := scoreReq("E2E-VALOR", cents, "00000001")
		score, reasons := Score(req, ModelV1)

		extra := score - baseScore(cents)
		assert.GreaterOrEqual(t, extra, 0, "valor %d", cents)
		assert.LessOrEqual(t, extra, 4, "valor %d", cents)
		assert.NotContains(t, reasons, "inter_psp")
	}
}

func TestScoreAddsInterPSPPoints(t *testing.T) {
	same := scoreReq("E2E-PSP", 1_000, "00000001")
	other := scoreReq("E2E-PSP", 1_000, "00000002")

	sameScore, sameReasons := Score(same, ModelV1)
	otherScore, otherReasons := Score(other, ModelV1)

	assert.Equal(t, sameScore+5, otherScore)
	assert.NotContains(t, sameReasons, "inter_psp")
	assert.Contains(t, otherReasons, "inter_psp")
}

func TestScoreReasonHighAmount(t *testing.T) {
	_, reasons := Score(scoreReq("E2E-A", 10_000, "00000001"), ModelV1) // R$ 100, base 36
	assert.NotContains(t, reasons, "high_amount")

	_, reasons = Score(scoreReq("E2E-B", 100_000, "00000001"), ModelV1) // R$ 1.000, base 54
	assert.Contains(t, reasons, "high_amount")
}

func TestUrubuAmountAlwaysScores99(t *testing.T) {
	for _, id := range []string{"E2E-1", "E2E-2", "outro-id"} {
		score, reasons := Score(scoreReq(id, 66_666, "00000002"), ModelV1)
		assert.Equal(t, 99, score, id)
		assert.Equal(t, []string{"urubu_amount"}, reasons, id)
	}

	// Centavos vizinhos não são o urubu e seguem o modelo normal.
	for _, cents := range []int64{66_665, 66_667} {
		score, reasons := Score(scoreReq("E2E-VIZINHO", cents, "00000001"), ModelV1)
		assert.NotEqual(t, 99, score, cents)
		assert.NotContains(t, reasons, "urubu_amount", cents)
	}
}

func TestScoreIsDeterministic(t *testing.T) {
	req := scoreReq("E2E-DETERMINISTICO", 123_456, "00000002")
	wantScore, wantReasons := Score(req, ModelV2)

	for range 1000 {
		score, reasons := Score(req, ModelV2)
		require.Equal(t, wantScore, score)
		require.Equal(t, wantReasons, reasons)
	}
}

func TestScoreStaysWithin0And100(t *testing.T) {
	amounts := []int64{
		math.MinInt64, -1_000_000, -100, -1, 0, 1, 99, 100,
		66_665, 66_666, 66_667,
		1_000_000, 1_000_000_000_000, math.MaxInt64,
	}
	for _, version := range []string{ModelV1, ModelV2} {
		for _, cents := range amounts {
			for _, payee := range []string{"00000001", "00000002"} {
				score, _ := Score(scoreReq("E2E-LIMITE", cents, payee), version)
				assert.GreaterOrEqual(t, score, 0, "valor %d versao %s", cents, version)
				assert.LessOrEqual(t, score, 100, "valor %d versao %s", cents, version)
			}
		}
	}

	// O maior valor possível passa de 100 no modelo bruto e precisa ser limitado.
	score, _ := Score(scoreReq("E2E-TETO", math.MaxInt64, "00000002"), ModelV1)
	assert.Equal(t, 100, score)
}

func TestV2AddsHighValueRuleAboveR5000(t *testing.T) {
	req := scoreReq("E2E-V2", 600_000, "00000002") // R$ 6.000
	v1Score, v1Reasons := Score(req, ModelV1)
	v2Score, v2Reasons := Score(req, ModelV2)

	assert.Equal(t, v1Score+10, v2Score)
	assert.NotContains(t, v1Reasons, "v2_high_value_rule")
	assert.Contains(t, v2Reasons, "v2_high_value_rule")
}

func TestV2MatchesV1AtAndBelowR5000(t *testing.T) {
	for _, cents := range []int64{1_000, 499_999, 500_000} {
		req := scoreReq("E2E-IGUAL", cents, "00000002")
		v1Score, v1Reasons := Score(req, ModelV1)
		v2Score, v2Reasons := Score(req, ModelV2)

		assert.Equal(t, v1Score, v2Score, "valor %d", cents)
		assert.Equal(t, v1Reasons, v2Reasons, "valor %d", cents)
	}
}

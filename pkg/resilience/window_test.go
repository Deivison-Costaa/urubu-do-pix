package resilience

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

var t0 = time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)

func TestSlidingWindow_SomaResultadosDentroDaJanela(t *testing.T) {
	w := newSlidingWindow(t0, 10*time.Second, 10)

	w.record(t0, false)
	w.record(t0.Add(500*time.Millisecond), true)
	w.record(t0.Add(3*time.Second), true)

	successes, failures := w.totals(t0.Add(3 * time.Second))
	assert.Equal(t, 1, successes)
	assert.Equal(t, 2, failures)
}

func TestSlidingWindow_DesliziaEEsqueceOsBucketsAntigos(t *testing.T) {
	w := newSlidingWindow(t0, 10*time.Second, 10) // buckets de 1s

	w.record(t0, true)                             // época 0
	w.record(t0.Add(5*time.Second), true)          // época 5
	w.record(t0.Add(9*time.Second), false)         // época 9
	w.record(t0.Add(9500*time.Millisecond), false) // época 9

	tests := []struct {
		name         string
		at           time.Duration
		wantSuccess  int
		wantFailures int
	}{
		{"tudo ainda na janela (época 9)", 9 * time.Second, 2, 2},
		{"época 0 ainda vale na época 9", 9999 * time.Millisecond, 2, 2},
		{"época 0 sai da janela na época 10", 10 * time.Second, 2, 1},
		{"época 5 sai na época 15", 15 * time.Second, 2, 0},
		{"época 9 sai na época 19", 19 * time.Second, 0, 0},
		{"muito depois está tudo esquecido", time.Hour, 0, 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s, f := w.totals(t0.Add(tc.at))
			assert.Equal(t, tc.wantSuccess, s, "sucessos")
			assert.Equal(t, tc.wantFailures, f, "falhas")
		})
	}
}

func TestSlidingWindow_ReaproveitaBucketDeVoltaAnterior(t *testing.T) {
	w := newSlidingWindow(t0, 10*time.Second, 10)

	w.record(t0, true) // falha na época 0, índice 0
	// Época 10 cai no mesmo índice do anel: o bucket antigo (com a falha) deve
	// ser zerado antes de receber o novo resultado (um sucesso).
	w.record(t0.Add(10*time.Second), false)

	s, f := w.totals(t0.Add(10 * time.Second))
	assert.Equal(t, 1, s)
	assert.Equal(t, 0, f, "a falha da volta anterior não pode sobreviver")
}

func TestSlidingWindow_Reset(t *testing.T) {
	w := newSlidingWindow(t0, 10*time.Second, 10)
	w.record(t0, true)
	w.record(t0, false)

	w.reset()

	s, f := w.totals(t0)
	assert.Zero(t, s)
	assert.Zero(t, f)
}

func TestSlidingWindow_LarguraMinimaDeUmNanosegundo(t *testing.T) {
	// Janela menor que o número de buckets não pode gerar largura zero
	// (divisão por zero em epochOf).
	w := newSlidingWindow(t0, 5*time.Nanosecond, 10)
	assert.NotPanics(t, func() { w.record(t0, true) })
}

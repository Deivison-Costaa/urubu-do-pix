package dict

import (
	"sync"
	"time"
)

// sampler deixa passar no máximo um evento por intervalo. Serve para logar
// falhas do Redis sem inundar o log: com milhares de consultas por segundo e o
// Redis fora, cada uma falharia e geraria uma linha.
type sampler struct {
	interval time.Duration
	now      func() time.Time

	mu         sync.Mutex
	last       time.Time
	suppressed int
}

func newSampler(interval time.Duration) *sampler {
	return &sampler{interval: interval, now: time.Now}
}

// allow diz se este evento deve ser logado. Quando sim, devolve também quantos
// eventos foram descartados desde o último logado.
func (s *sampler) allow() (ok bool, suppressed int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	if !s.last.IsZero() && now.Sub(s.last) < s.interval {
		s.suppressed++
		return false, 0
	}
	s.last = now
	suppressed = s.suppressed
	s.suppressed = 0
	return true, suppressed
}

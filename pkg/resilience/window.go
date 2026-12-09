package resilience

// Janela deslizante em buckets (sliding window).
//
// O circuit breaker decide olhando a taxa de falhas "recente". Existem duas
// maneiras ingênuas de medir isso, ambas ruins:
//
//   - Contadores desde sempre: uma dependência que funcionou 1 milhão de vezes
//     e agora falha 100% levaria muito tempo para passar de 50% de falhas.
//   - Janela fixa zerada de tempos em tempos: logo depois do reset não há
//     histórico nenhum, e uma rajada de falhas na virada fica partida em duas.
//
// A janela deslizante em buckets divide os últimos `Window` em `n` fatias de
// largura Window/n. Cada fatia (bucket) guarda quantos sucessos e falhas
// ocorreram nela. A cada instante vale a soma das n fatias mais recentes; ao
// passar o tempo a fatia mais velha sai da soma e a atual entra: o histórico
// desliza em passos de Window/n, sem saltos bruscos e com custo O(n) pequeno e
// fixo (nada é guardado por requisição).
//
// Os buckets formam um anel: o bucket do instante t é o de índice
// (t / largura) mod n. Para saber se o conteúdo de um bucket ainda é válido,
// cada um guarda o número da fatia de tempo ("época") a que pertence; se a
// época não é a atual, o bucket guarda dados de uma volta anterior do anel e
// é zerado antes de ser reaproveitado.

import "time"

// bucket guarda as contagens de uma fatia de tempo.
type bucket struct {
	epoch     int64 // número da fatia de tempo a que o bucket pertence
	successes int
	failures  int
}

// slidingWindow não é seguro para uso concorrente; o CircuitBreaker a protege
// com o seu mutex.
type slidingWindow struct {
	origin  time.Time     // instante zero das épocas
	width   time.Duration // largura de cada bucket
	buckets []bucket
}

// newSlidingWindow cria uma janela de `window` de duração dividida em n buckets.
func newSlidingWindow(origin time.Time, window time.Duration, n int) *slidingWindow {
	width := window / time.Duration(n)
	if width <= 0 {
		width = 1
	}
	return &slidingWindow{origin: origin, width: width, buckets: make([]bucket, n)}
}

// epochOf converte um instante no número da fatia de tempo correspondente.
func (w *slidingWindow) epochOf(now time.Time) int64 {
	return int64(now.Sub(w.origin) / w.width)
}

// slot devolve o bucket da época dada, zerando-o se guardava uma volta antiga.
func (w *slidingWindow) slot(epoch int64) *bucket {
	n := int64(len(w.buckets))
	b := &w.buckets[((epoch%n)+n)%n]
	if b.epoch != epoch {
		*b = bucket{epoch: epoch}
	}
	return b
}

// record registra um resultado no bucket do instante `now`.
func (w *slidingWindow) record(now time.Time, failure bool) {
	b := w.slot(w.epochOf(now))
	if failure {
		b.failures++
	} else {
		b.successes++
	}
}

// totals soma sucessos e falhas das n fatias mais recentes (a atual e as n-1
// anteriores). Buckets de épocas mais antigas já saíram da janela.
func (w *slidingWindow) totals(now time.Time) (successes, failures int) {
	current := w.epochOf(now)
	n := int64(len(w.buckets))
	for i := range w.buckets {
		b := &w.buckets[i]
		if age := current - b.epoch; age >= 0 && age < n {
			successes += b.successes
			failures += b.failures
		}
	}
	return successes, failures
}

// reset esquece todo o histórico.
func (w *slidingWindow) reset() {
	clear(w.buckets)
}

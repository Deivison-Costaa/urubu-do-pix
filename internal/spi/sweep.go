package spi

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Deivison-Costaa/urubu-do-pix/pkg/contracts"
)

// sweepBatchSize é quantas transferências vencidas cada transação da varredura
// processa. Lotes limitam o tempo que os locks ficam presos.
const sweepBatchSize = 500

// RunSweeper executa a varredura de prazo a cada interval até ctx terminar.
// Uma falha (banco fora, por exemplo) é logada e a varredura tenta de novo no
// próximo tick: nunca derruba o serviço, porque a varredura é idempotente e o
// dinheiro bloqueado só fica parado até ela voltar.
func (s *Service) RunSweeper(ctx context.Context, interval time.Duration) error {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
		n, err := s.SweepOnce(ctx)
		switch {
		case err != nil && ctx.Err() == nil:
			s.log.Error("deadline sweep failed", "error", err.Error())
		case n > 0:
			s.log.Info("transfers rejected by deadline", "count", n)
		}
	}
}

// SweepOnce rejeita por TIMEOUT todas as transferências AWAITING_ACCEPT cujo
// prazo (accept_deadline) já passou, em lotes, e devolve quantas rejeitou.
// Repete enquanto o lote vier cheio.
func (s *Service) SweepOnce(ctx context.Context) (int, error) {
	total := 0
	for {
		n, err := s.sweepBatch(ctx)
		total += n
		if err != nil {
			return total, err
		}
		if n < sweepBatchSize {
			return total, nil
		}
	}
}

// sweepBatch processa um lote numa única transação.
//
// FOR UPDATE SKIP LOCKED: linhas que outra transação está mexendo agora (uma
// CreditResponse chegando neste instante, ou outra instância varrendo) são
// puladas em vez de esperadas. Se for uma resposta que aceita, ela liquida; se
// a varredura ganhou, a resposta, ao pegar o lock, vê REJECTED e só reenvia o
// notice. Nos dois casos a linha é decidida uma única vez, sob lock.
func (s *Service) sweepBatch(ctx context.Context) (int, error) {
	n := 0
	err := s.runTx(ctx, func(ctx context.Context, tx pgx.Tx, eff *effects) error {
		n = 0
		// now() (e não clock_timestamp()) para o planejador poder usar o
		// índice parcial como limite de busca.
		rows, err := tx.Query(ctx, `
SELECT `+transferColumns+`
  FROM transfers
 WHERE status = 'AWAITING_ACCEPT' AND accept_deadline < now()
 ORDER BY accept_deadline
 LIMIT $1
   FOR UPDATE SKIP LOCKED`, sweepBatchSize)
		if err != nil {
			return fmt.Errorf("select expired transfers: %w", err)
		}
		expired, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (transfer, error) { return scanTransfer(row) })
		if err != nil {
			return fmt.Errorf("read expired transfers: %w", err)
		}

		// Primeiro todas as linhas de transferência (já travadas acima), depois
		// os shards das reservas, em ordem de (ispb, shard) (ver reserveDeltas).
		deltas := newReserveDeltas(s.shards)
		for _, t := range expired {
			if err := rejectHeld(ctx, tx, t, contracts.ReasonTimeout, deltas, eff); err != nil {
				return err
			}
		}
		if err := deltas.apply(ctx, tx); err != nil {
			return err
		}
		n = len(expired)
		return nil
	})
	return n, err
}

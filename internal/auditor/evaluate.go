// Package auditor implementa o auditor de invariantes do Urubu do Pix: o juiz
// do projeto. Ele lê (via mTLS) os snapshots e as listas paginadas do SPI e dos
// PSPs, nunca os bancos de dados, e verifica as invariantes da seção 6.5 de
// docs/arquitetura/contratos.md.
//
// O núcleo é a função pura Evaluate, que não faz I/O. Coleta (Collector),
// espera por quiescência (Checker) e exposição (Server) ficam em volta dela.
package auditor

import (
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/Deivison-Costaa/urubu-do-pix/pkg/contracts"
)

// Nomes das invariantes, exatamente como na seção 6.5 do contrato. São também
// o valor do rótulo "invariant" da métrica auditor_invariant_ok.
const (
	InvSPIConservation         = "spi_conservation"
	InvNoDuplicateSettlement   = "no_duplicate_settlement"
	InvPSPLedgerMatchesBalance = "psp_ledger_matches_balance"
	InvGlobalConservation      = "global_conservation"
	InvPSPBacking              = "psp_backing"
	InvAllFinal                = "all_final"
	InvCrossReconciliation     = "cross_reconciliation"
)

// AlwaysInvariants valem a qualquer instante, mesmo com pagamentos em curso.
var AlwaysInvariants = []string{
	InvSPIConservation,
	InvNoDuplicateSettlement,
	InvPSPLedgerMatchesBalance,
}

// QuiescentInvariants só fazem sentido com o sistema em repouso: dinheiro em
// trânsito entre SPI e PSPs faria qualquer uma delas falhar sem haver defeito.
var QuiescentInvariants = []string{
	InvGlobalConservation,
	InvPSPBacking,
	InvAllFinal,
	InvCrossReconciliation,
}

// Estados como strings, para comparar com AuditPayment.Status (que é string).
const (
	paymentPending   = string(contracts.PaymentPending)
	paymentCompleted = string(contracts.PaymentCompleted)
	paymentRefunded  = string(contracts.PaymentRefunded)
	paymentRejected  = string(contracts.PaymentRejected)

	inboundAccepted  = string(contracts.InboundAccepted)
	inboundRejected  = string(contracts.InboundRejected)
	inboundCompleted = string(contracts.InboundCompleted)
)

// Input é tudo de que Evaluate precisa. Os campos Transfers e Payments só são
// lidos quando Quiescent é true (é a conciliação cruzada que os usa).
type Input struct {
	SPI  contracts.SPISnapshot
	PSPs []contracts.PSPSnapshot

	// Transfers é a lista completa de transferências do SPI.
	Transfers []contracts.AuditTransfer
	// Payments é a lista completa de cada PSP, indexada pelo ISPB: itens OUT e
	// INTERNAL (direction=out) e IN (direction=in), distinguidos por Direction.
	Payments map[string][]contracts.AuditPayment

	// Quiescent diz que o chamador verificou que o sistema está em repouso.
	// Sem isso só as invariantes de AlwaysInvariants são avaliadas.
	Quiescent bool
}

// Evaluate verifica as invariantes sobre os dados de entrada. É pura: sem I/O,
// sem relógio, resultado determinístico. Devolve sempre as invariantes
// "sempre"; as de quiescência só entram quando in.Quiescent é true.
func Evaluate(in Input) []contracts.InvariantResult {
	psps := sortedPSPs(in.PSPs)
	results := []contracts.InvariantResult{
		spiConservation(in.SPI),
		noDuplicateSettlement(in.SPI),
		pspLedgerMatchesBalance(psps),
	}
	if !in.Quiescent {
		return results
	}
	return append(results,
		globalConservation(in.SPI, psps),
		pspBacking(in.SPI, psps),
		allFinal(in, psps),
		crossReconciliation(in, psps),
	)
}

// sortedPSPs devolve uma cópia dos snapshots ordenada por ISPB, para que os
// detalhes do relatório sejam estáveis.
func sortedPSPs(in []contracts.PSPSnapshot) []contracts.PSPSnapshot {
	out := slices.Clone(in)
	sort.SliceStable(out, func(i, j int) bool { return out[i].ISPB < out[j].ISPB })
	return out
}

func result(name string, ok bool, detail string) contracts.InvariantResult {
	return contracts.InvariantResult{Name: name, OK: ok, Detail: detail}
}

// spiConservation: Σ reservas + valor bloqueado = total inicial.
func spiConservation(s contracts.SPISnapshot) contracts.InvariantResult {
	var reserves int64
	for _, v := range s.Reserves {
		reserves += v
	}
	detail := fmt.Sprintf("reserves=%d held=%d initial=%d", reserves, s.HeldCents, s.InitialTotalCents)
	// Um total inicial zerado significa SPI sem bootstrap: a igualdade seria
	// trivialmente verdadeira (0 = 0), e um juiz não pode aprovar isso.
	if s.InitialTotalCents <= 0 {
		return result(InvSPIConservation, false, detail+" (initial total is not set)")
	}
	if diff := reserves + s.HeldCents - s.InitialTotalCents; diff != 0 {
		return result(InvSPIConservation, false, fmt.Sprintf("%s diff=%d", detail, diff))
	}
	return result(InvSPIConservation, true, detail)
}

// noDuplicateSettlement: nenhum EndToEndID liquidado mais de uma vez.
func noDuplicateSettlement(s contracts.SPISnapshot) contracts.InvariantResult {
	return result(InvNoDuplicateSettlement, s.DuplicateSettlements == 0,
		fmt.Sprintf("duplicate_settlements=%d", s.DuplicateSettlements))
}

// pspLedgerMatchesBalance: em cada PSP, Σ lançamentos = Σ saldos dos clientes.
func pspLedgerMatchesBalance(psps []contracts.PSPSnapshot) contracts.InvariantResult {
	if len(psps) == 0 {
		return result(InvPSPLedgerMatchesBalance, false, "no psp snapshots")
	}
	ok := true
	parts := make([]string, 0, len(psps))
	for _, p := range psps {
		part := fmt.Sprintf("%s ledger=%d customers=%d", p.ISPB, p.LedgerBalanceCents, p.CustomerBalanceCents)
		if diff := p.LedgerBalanceCents - p.CustomerBalanceCents; diff != 0 {
			ok = false
			part += fmt.Sprintf(" MISMATCH diff=%d", diff)
		}
		parts = append(parts, part)
	}
	return result(InvPSPLedgerMatchesBalance, ok, strings.Join(parts, "; "))
}

// globalConservation: Σ saldos de clientes de todos os PSPs = total inicial.
func globalConservation(s contracts.SPISnapshot, psps []contracts.PSPSnapshot) contracts.InvariantResult {
	var customers int64
	parts := make([]string, 0, len(psps))
	for _, p := range psps {
		customers += p.CustomerBalanceCents
		parts = append(parts, fmt.Sprintf("%s=%d", p.ISPB, p.CustomerBalanceCents))
	}
	detail := fmt.Sprintf("customers=%d initial=%d (%s)", customers, s.InitialTotalCents, strings.Join(parts, " "))
	if s.InitialTotalCents <= 0 || len(psps) == 0 {
		return result(InvGlobalConservation, false, detail+" (nothing to compare)")
	}
	if diff := customers - s.InitialTotalCents; diff != 0 {
		return result(InvGlobalConservation, false, fmt.Sprintf("%s diff=%d", detail, diff))
	}
	return result(InvGlobalConservation, true, detail)
}

// pspBacking: a reserva de cada PSP no SPI é igual ao saldo agregado dos seus
// clientes (o dinheiro dos clientes está lastreado na reserva).
func pspBacking(s contracts.SPISnapshot, psps []contracts.PSPSnapshot) contracts.InvariantResult {
	if len(psps) == 0 {
		return result(InvPSPBacking, false, "no psp snapshots")
	}
	ok := true
	parts := make([]string, 0, len(psps))
	known := make(map[string]bool, len(psps))
	for _, p := range psps {
		known[p.ISPB] = true
		reserve, has := s.Reserves[p.ISPB]
		part := fmt.Sprintf("%s reserve=%d customers=%d", p.ISPB, reserve, p.CustomerBalanceCents)
		switch {
		case !has:
			ok = false
			part = fmt.Sprintf("%s reserve=missing customers=%d MISMATCH", p.ISPB, p.CustomerBalanceCents)
		case reserve != p.CustomerBalanceCents:
			ok = false
			part += fmt.Sprintf(" MISMATCH diff=%d", reserve-p.CustomerBalanceCents)
		}
		parts = append(parts, part)
	}
	// Reserva de um participante que o auditor não enxerga: dinheiro sem
	// contrapartida verificável.
	for _, ispb := range sortedKeys(s.Reserves) {
		if !known[ispb] {
			ok = false
			parts = append(parts, fmt.Sprintf("%s reserve=%d has no psp snapshot MISMATCH", ispb, s.Reserves[ispb]))
		}
	}
	return result(InvPSPBacking, ok, strings.Join(parts, "; "))
}

// allFinal: nenhum estado intermediário (AWAITING_ACCEPT, PENDING, ACCEPTED,
// valor bloqueado ou outbox com mensagens por publicar). Confere os snapshots e
// também as listas, para não depender só da palavra do chamador sobre a
// quiescência.
func allFinal(in Input, psps []contracts.PSPSnapshot) contracts.InvariantResult {
	problems := intermediateStates(in.SPI, psps)
	addf := func(format string, args ...any) { problems = append(problems, fmt.Sprintf(format, args...)) }

	awaiting := 0
	for _, t := range in.Transfers {
		if t.Status == contracts.TransferAwaitingAccept {
			awaiting++
		}
	}
	if awaiting != 0 {
		addf("spi transfer list has %d awaiting_accept", awaiting)
	}

	for _, ispb := range sortedKeys(in.Payments) {
		pending, accepted := 0, 0
		for _, pay := range in.Payments[ispb] {
			switch {
			case pay.Direction == contracts.DirectionIn && pay.Status == inboundAccepted:
				accepted++
			case pay.Direction != contracts.DirectionIn && pay.Status == paymentPending:
				pending++
			}
		}
		if pending != 0 {
			addf("psp %s payment list has %d pending", ispb, pending)
		}
		if accepted != 0 {
			addf("psp %s payment list has %d accepted", ispb, accepted)
		}
	}

	if len(problems) > 0 {
		return result(InvAllFinal, false, "intermediate state: "+strings.Join(problems, "; "))
	}
	return result(InvAllFinal, true, "no intermediate states: spi awaiting_accept=0 held=0 outbox_pending=0; psps pending=0 accepted=0 outbox_pending=0")
}

// sortedKeys devolve as chaves de um mapa de strings em ordem.
func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// intermediateStates lista, em texto, o que os snapshots ainda mostram fora de
// um estado final: transferências aguardando aceite, valor bloqueado,
// pagamentos PENDING, inbounds ACCEPTED e outboxes com mensagens por publicar.
func intermediateStates(spi contracts.SPISnapshot, psps []contracts.PSPSnapshot) []string {
	var out []string
	addf := func(format string, args ...any) { out = append(out, fmt.Sprintf(format, args...)) }

	if t := spi.Transfers[contracts.TransferAwaitingAccept]; t.Count != 0 || t.AmountCents != 0 {
		addf("spi awaiting_accept=%d (%dc)", t.Count, t.AmountCents)
	}
	if spi.HeldCents != 0 {
		addf("spi held=%dc", spi.HeldCents)
	}
	if spi.OutboxPending != 0 {
		addf("spi outbox_pending=%d", spi.OutboxPending)
	}
	for _, p := range psps {
		if t := p.Outbound[contracts.PaymentPending]; t.Count != 0 || t.AmountCents != 0 {
			addf("psp %s pending=%d (%dc)", p.ISPB, t.Count, t.AmountCents)
		}
		if t := p.Inbound[contracts.InboundAccepted]; t.Count != 0 || t.AmountCents != 0 {
			addf("psp %s accepted=%d (%dc)", p.ISPB, t.Count, t.AmountCents)
		}
		if p.OutboxPending != 0 {
			addf("psp %s outbox_pending=%d", p.ISPB, p.OutboxPending)
		}
	}
	return out
}

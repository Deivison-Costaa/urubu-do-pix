package auditor

import (
	"fmt"
	"sort"
	"strings"

	"github.com/Deivison-Costaa/urubu-do-pix/pkg/contracts"
)

// maxExamples é quantos exemplos de divergência o detalhe da conciliação traz.
const maxExamples = 10

// Tipos de divergência da conciliação cruzada. São estáveis: aparecem no
// detalhe do relatório e os testes dependem deles.
const (
	// Lado do SPI: o que cada transferência exige do pagador e do recebedor.
	divTransferWithoutOut    = "transfer_without_out"
	divPayerPSPUnknown       = "payer_psp_unknown"
	divAmountMismatchOut     = "amount_mismatch_out"
	divSettledOutNotDone     = "settled_out_not_completed"
	divRejectedOutNotRefund  = "rejected_out_not_refunded"
	divOutRejectedInSPI      = "out_rejected_in_spi"
	divPayeePSPUnknown       = "payee_psp_unknown"
	divSettledWithoutIn      = "settled_without_in"
	divSettledInNotDone      = "settled_in_not_completed"
	divRejectedInNotRejected = "rejected_in_not_rejected"
	divAmountMismatchIn      = "amount_mismatch_in"
	divTransferNotFinal      = "transfer_not_final"
	divUnknownTransferStatus = "unknown_transfer_status"

	// Lado dos PSPs: o que cada pagamento exige do SPI.
	divOutWithoutTransfer = "out_without_transfer"
	divOutPayerMismatch   = "out_payer_mismatch"
	divInWithoutTransfer  = "in_without_transfer"
	divInPayeeMismatch    = "in_payee_mismatch"
	divInternalInSPI      = "internal_in_spi"
	divUnknownOutStatus   = "unknown_out_status"
	divUnknownInStatus    = "unknown_in_status"

	// Sanidade dos próprios dados lidos.
	divDuplicateTransfer = "duplicate_transfer"
	divDuplicatePayment  = "duplicate_payment"
	divEmptyEndToEndID   = "empty_end_to_end_id"
	divUnknownDirection  = "unknown_direction"
	divSnapshotMismatch  = "snapshot_list_mismatch"
)

// divergence é uma inconsistência encontrada na conciliação.
type divergence struct {
	kind string
	e2e  string
	msg  string
}

type reconciler struct {
	divs []divergence
}

func (r *reconciler) add(kind, e2e, format string, args ...any) {
	r.divs = append(r.divs, divergence{kind: kind, e2e: e2e, msg: fmt.Sprintf(format, args...)})
}

// book são os pagamentos de um PSP indexados por EndToEndID.
type book struct {
	out      map[string]contracts.AuditPayment // direction OUT
	in       map[string]contracts.AuditPayment // direction IN
	internal map[string]contracts.AuditPayment // direction INTERNAL (ignorado na conciliação com o SPI)

	// Contagem de linhas por estado, para conferir contra o snapshot.
	outboundCounts map[string]int64 // OUT + INTERNAL
	inboundCounts  map[string]int64 // IN
}

func newBook() *book {
	return &book{
		out:            map[string]contracts.AuditPayment{},
		in:             map[string]contracts.AuditPayment{},
		internal:       map[string]contracts.AuditPayment{},
		outboundCounts: map[string]int64{},
		inboundCounts:  map[string]int64{},
	}
}

// crossReconciliation concilia, por EndToEndID, o que o SPI registrou com o
// que cada PSP registrou. Só faz sentido com o sistema em repouso.
func crossReconciliation(in Input, psps []contracts.PSPSnapshot) contracts.InvariantResult {
	r := &reconciler{}

	// Participantes que o auditor enxerga: os que têm snapshot ou lista.
	books := map[string]*book{}
	for _, p := range psps {
		books[p.ISPB] = newBook()
	}
	for _, ispb := range sortedKeys(in.Payments) {
		if books[ispb] == nil {
			books[ispb] = newBook()
		}
	}

	transfers, transferCounts := r.indexTransfers(in.Transfers)
	for _, ispb := range sortedKeys(in.Payments) {
		r.indexPayments(ispb, books[ispb], in.Payments[ispb])
	}

	r.checkTransfers(transfers, books)
	r.checkPayments(transfers, books)
	r.checkCounts(in.SPI, psps, books, transferCounts)

	var outN, inN, internalN int
	for _, b := range books {
		outN += len(b.out)
		inN += len(b.in)
		internalN += len(b.internal)
	}
	if len(r.divs) == 0 {
		return result(InvCrossReconciliation, true,
			fmt.Sprintf("transfers=%d out=%d in=%d internal_ignored=%d", len(transfers), outN, inN, internalN))
	}
	return result(InvCrossReconciliation, false, r.summary())
}

// indexTransfers indexa as transferências do SPI e conta as linhas por estado.
func (r *reconciler) indexTransfers(list []contracts.AuditTransfer) (map[string]contracts.AuditTransfer, map[string]int64) {
	byID := make(map[string]contracts.AuditTransfer, len(list))
	counts := map[string]int64{}
	for _, t := range list {
		counts[string(t.Status)]++
		switch {
		case t.EndToEndID == "":
			r.add(divEmptyEndToEndID, "", "spi transfer without end_to_end_id")
		default:
			if _, dup := byID[t.EndToEndID]; dup {
				r.add(divDuplicateTransfer, t.EndToEndID, "spi listed the transfer more than once")
				continue
			}
			byID[t.EndToEndID] = t
		}
	}
	return byID, counts
}

// indexPayments indexa a lista de um PSP por direção.
func (r *reconciler) indexPayments(ispb string, b *book, list []contracts.AuditPayment) {
	for _, p := range list {
		var target map[string]contracts.AuditPayment
		switch p.Direction {
		case contracts.DirectionOut:
			target = b.out
			b.outboundCounts[p.Status]++
		case contracts.DirectionInternal:
			target = b.internal
			b.outboundCounts[p.Status]++
		case contracts.DirectionIn:
			target = b.in
			b.inboundCounts[p.Status]++
		default:
			r.add(divUnknownDirection, p.EndToEndID, "psp %s listed direction %q", ispb, p.Direction)
			continue
		}
		if p.EndToEndID == "" {
			r.add(divEmptyEndToEndID, "", "psp %s listed a %s payment without end_to_end_id", ispb, p.Direction)
			continue
		}
		if _, dup := target[p.EndToEndID]; dup {
			r.add(divDuplicatePayment, p.EndToEndID, "psp %s listed the %s payment more than once", ispb, p.Direction)
			continue
		}
		target[p.EndToEndID] = p
	}
}

// checkTransfers parte de cada transferência do SPI e confere o pagador e o
// recebedor.
func (r *reconciler) checkTransfers(transfers map[string]contracts.AuditTransfer, books map[string]*book) {
	for _, e2e := range sortedKeys(transfers) {
		t := transfers[e2e]

		switch t.Status {
		case contracts.TransferSettled, contracts.TransferRejected:
		case contracts.TransferAwaitingAccept:
			r.add(divTransferNotFinal, e2e, "spi transfer is still AWAITING_ACCEPT")
		default:
			r.add(divUnknownTransferStatus, e2e, "spi transfer has unknown status %q", t.Status)
		}

		// Pagador: toda transferência do SPI nasceu de um OUT do PSP pagador.
		if payer := books[t.PayerISPB]; payer == nil {
			r.add(divPayerPSPUnknown, e2e, "payer psp %s is not audited", t.PayerISPB)
		} else if o, found := payer.out[e2e]; !found {
			// Se o PSP registrou o pagamento como INTERNAL, o problema é outro
			// (e é reportado pelo lado dos PSPs).
			if _, internal := payer.internal[e2e]; !internal {
				r.add(divTransferWithoutOut, e2e, "spi has a %s transfer but payer %s has no OUT payment", t.Status, t.PayerISPB)
			}
		} else {
			if o.AmountCents != t.AmountCents {
				r.add(divAmountMismatchOut, e2e, "amount differs: spi=%d payer %s OUT=%d", t.AmountCents, t.PayerISPB, o.AmountCents)
			}
			switch {
			case o.Status == paymentRejected:
				// REJECTED no PSP é recusa antes do débito: nunca chega ao SPI.
				r.add(divOutRejectedInSPI, e2e, "payer %s OUT is REJECTED (refused before the debit) but spi has it as %s", t.PayerISPB, t.Status)
			case t.Status == contracts.TransferSettled && o.Status != paymentCompleted:
				r.add(divSettledOutNotDone, e2e, "spi SETTLED but payer %s OUT is %s", t.PayerISPB, o.Status)
			case t.Status == contracts.TransferRejected && o.Status != paymentRefunded:
				r.add(divRejectedOutNotRefund, e2e, "spi REJECTED but payer %s OUT is %s", t.PayerISPB, o.Status)
			}
		}

		// Recebedor: só importa para transferências finais.
		if t.Status != contracts.TransferSettled && t.Status != contracts.TransferRejected {
			continue
		}
		payee := books[t.PayeeISPB]
		var inPay contracts.AuditPayment
		found := false
		if payee != nil {
			inPay, found = payee.in[e2e]
		}
		if found && inPay.AmountCents != t.AmountCents {
			r.add(divAmountMismatchIn, e2e, "amount differs: spi=%d payee %s IN=%d", t.AmountCents, t.PayeeISPB, inPay.AmountCents)
		}
		switch t.Status {
		case contracts.TransferSettled:
			switch {
			case payee == nil:
				r.add(divPayeePSPUnknown, e2e, "spi SETTLED but payee psp %s is not audited", t.PayeeISPB)
			case !found:
				r.add(divSettledWithoutIn, e2e, "spi SETTLED but payee %s has no IN payment", t.PayeeISPB)
			case inPay.Status != inboundCompleted:
				r.add(divSettledInNotDone, e2e, "spi SETTLED but payee %s IN is %s", t.PayeeISPB, inPay.Status)
			}
		case contracts.TransferRejected:
			if found && inPay.Status != inboundRejected {
				r.add(divRejectedInNotRejected, e2e, "spi REJECTED but payee %s IN is %s", t.PayeeISPB, inPay.Status)
			}
		}
	}
}

// checkPayments parte de cada pagamento dos PSPs e exige a transferência
// correspondente no SPI. As relações de estado já foram conferidas por
// checkTransfers; aqui ficam os pagamentos sem par e os cruzados.
func (r *reconciler) checkPayments(transfers map[string]contracts.AuditTransfer, books map[string]*book) {
	for _, ispb := range sortedKeys(books) {
		b := books[ispb]

		for _, e2e := range sortedKeys(b.out) {
			o := b.out[e2e]
			switch o.Status {
			case paymentPending, paymentCompleted, paymentRefunded, paymentRejected:
			default:
				r.add(divUnknownOutStatus, e2e, "psp %s OUT has unknown status %q", ispb, o.Status)
			}
			t, ok := transfers[e2e]
			switch {
			case !ok && o.Status == paymentRejected:
				// Recusa antes do débito: o correto é o SPI não ter nada.
			case !ok:
				r.add(divOutWithoutTransfer, e2e, "psp %s OUT is %s but spi has no transfer", ispb, o.Status)
			case t.PayerISPB != ispb:
				r.add(divOutPayerMismatch, e2e, "psp %s OUT but spi says the payer is %s", ispb, t.PayerISPB)
			}
		}

		// INTERNAL é ignorado na conciliação com o SPI, mas um pagamento interno
		// nunca passa pelo SPI: se ele aparece lá, o dinheiro pode ter se movido
		// duas vezes.
		for _, e2e := range sortedKeys(b.internal) {
			if t, ok := transfers[e2e]; ok {
				r.add(divInternalInSPI, e2e, "psp %s INTERNAL payment also exists in the spi as %s", ispb, t.Status)
			}
		}

		for _, e2e := range sortedKeys(b.in) {
			i := b.in[e2e]
			switch i.Status {
			case inboundAccepted, inboundRejected, inboundCompleted:
			default:
				r.add(divUnknownInStatus, e2e, "psp %s IN has unknown status %q", ispb, i.Status)
			}
			t, ok := transfers[e2e]
			switch {
			case !ok:
				r.add(divInWithoutTransfer, e2e, "psp %s IN is %s but spi has no transfer (orphan)", ispb, i.Status)
			case t.PayeeISPB != ispb:
				r.add(divInPayeeMismatch, e2e, "psp %s IN but spi says the payee is %s", ispb, t.PayeeISPB)
			}
		}
	}
}

// checkCounts confere se as listas paginadas e os snapshots contam as mesmas
// linhas por estado. Uma paginação que perde ou repete itens apareceria como
// divergência fantasma; aqui ela é apontada pelo que é.
func (r *reconciler) checkCounts(spi contracts.SPISnapshot, psps []contracts.PSPSnapshot, books map[string]*book, transferCounts map[string]int64) {
	r.compareCounts("spi transfers", totalsCounts(spi.Transfers), transferCounts)
	for _, p := range psps {
		b := books[p.ISPB]
		r.compareCounts("psp "+p.ISPB+" outbound", totalsCounts(p.Outbound), b.outboundCounts)
		r.compareCounts("psp "+p.ISPB+" inbound", totalsCounts(p.Inbound), b.inboundCounts)
	}
}

func (r *reconciler) compareCounts(what string, snapshot, list map[string]int64) {
	statuses := map[string]bool{}
	for k := range snapshot {
		statuses[k] = true
	}
	for k := range list {
		statuses[k] = true
	}
	for _, status := range sortedKeys(statuses) {
		if snapshot[status] != list[status] {
			r.add(divSnapshotMismatch, "", "%s %s: snapshot counts %d but the paged list has %d", what, status, snapshot[status], list[status])
		}
	}
}

func totalsCounts[K ~string](m map[K]contracts.StatusTotals) map[string]int64 {
	out := make(map[string]int64, len(m))
	for k, v := range m {
		out[string(k)] = v.Count
	}
	return out
}

// summary monta o detalhe de uma conciliação com divergências: a contagem por
// tipo e até maxExamples exemplos, escolhidos em rodízio entre os tipos para
// que cada tipo apareça pelo menos uma vez.
func (r *reconciler) summary() string {
	byKind := map[string][]divergence{}
	for _, d := range r.divs {
		byKind[d.kind] = append(byKind[d.kind], d)
	}
	kinds := sortedKeys(byKind)
	counts := make([]string, 0, len(kinds))
	for _, k := range kinds {
		sort.SliceStable(byKind[k], func(i, j int) bool { return byKind[k][i].e2e < byKind[k][j].e2e })
		counts = append(counts, fmt.Sprintf("%s=%d", k, len(byKind[k])))
	}

	var examples []string
	for round := 0; len(examples) < maxExamples; round++ {
		added := false
		for _, k := range kinds {
			if round < len(byKind[k]) && len(examples) < maxExamples {
				examples = append(examples, formatExample(byKind[k][round]))
				added = true
			}
		}
		if !added {
			break
		}
	}

	return fmt.Sprintf("%d divergences (%s); examples: %s",
		len(r.divs), strings.Join(counts, ", "), strings.Join(examples, " | "))
}

func formatExample(d divergence) string {
	if d.e2e == "" {
		return d.msg
	}
	return d.e2e + ": " + d.msg
}

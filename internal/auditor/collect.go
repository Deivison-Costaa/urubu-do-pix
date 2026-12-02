package auditor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/Deivison-Costaa/urubu-do-pix/pkg/contracts"
)

// maxBodyBytes limita o corpo de qualquer resposta lida (uma página de 5000
// itens tem algumas centenas de KiB).
const maxBodyBytes = 64 << 20

// Caminhos da API de auditoria (seções 6.1 e 6.2 do contrato).
const (
	pathSnapshot  = "/internal/v1/audit/snapshot"
	pathTransfers = "/internal/v1/audit/transfers"
	pathPayments  = "/internal/v1/audit/payments"
)

// ClientFactory cria o cliente HTTP para falar com um servidor. serverName é o
// nome esperado no certificado dele (o host da URL), usado no mTLS.
type ClientFactory func(serverName string) (*http.Client, error)

// endpoint é uma fonte de dados: URL base e cliente HTTP.
type endpoint struct {
	name   string // para mensagens de erro: "spi", "psp 00000001"
	url    string
	client *http.Client
}

type pspEndpoint struct {
	endpoint
	ispb string
}

// Collector lê o SPI e os PSPs. É seguro para uso concorrente.
type Collector struct {
	spi      endpoint
	psps     []pspEndpoint // ordenados por ISPB
	pageSize int
}

// NewCollector monta o coletor a partir da configuração. newClient é chamado
// uma vez por fonte.
func NewCollector(cfg Config, newClient ClientFactory) (*Collector, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	pageSize := cfg.PageSize
	if pageSize <= 0 {
		pageSize = DefaultPageSize
	}

	build := func(name, raw string) (endpoint, error) {
		base, err := baseURL(raw)
		if err != nil {
			return endpoint{}, fmt.Errorf("%s: %w", name, err)
		}
		hc, err := newClient(serverName(base))
		if err != nil {
			return endpoint{}, fmt.Errorf("%s: %w", name, err)
		}
		return endpoint{name: name, url: base, client: hc}, nil
	}

	spi, err := build("spi", cfg.SPIURL)
	if err != nil {
		return nil, err
	}
	c := &Collector{spi: spi, pageSize: pageSize}
	for _, p := range sortedTargets(cfg.PSPs) {
		ep, err := build("psp "+p.ISPB, p.URL)
		if err != nil {
			return nil, err
		}
		c.psps = append(c.psps, pspEndpoint{endpoint: ep, ispb: p.ISPB})
	}
	return c, nil
}

func sortedTargets(in []PSPTarget) []PSPTarget {
	out := slices.Clone(in)
	slices.SortFunc(out, func(a, b PSPTarget) int { return strings.Compare(a.ISPB, b.ISPB) })
	return out
}

// Snapshots são as fotografias contábeis de todas as fontes, lidas em paralelo.
// PSPs segue a ordem de ISPB do coletor.
type Snapshots struct {
	SPI  contracts.SPISnapshot
	PSPs []contracts.PSPSnapshot
}

// Quiescent diz se os snapshots mostram o sistema em repouso: nenhuma
// transferência AWAITING_ACCEPT, nenhum pagamento PENDING, nenhum inbound
// ACCEPTED e todas as outboxes vazias.
func (s Snapshots) Quiescent() bool {
	if s.SPI.Transfers[contracts.TransferAwaitingAccept].Count != 0 || s.SPI.OutboxPending != 0 {
		return false
	}
	for _, p := range s.PSPs {
		if p.Outbound[contracts.PaymentPending].Count != 0 ||
			p.Inbound[contracts.InboundAccepted].Count != 0 ||
			p.OutboxPending != 0 {
			return false
		}
	}
	return true
}

// Stable diz se dois conjuntos de snapshots têm exatamente os mesmos números
// (saldos, contadores por estado, outboxes), ignorando o instante da leitura.
// Um estado ausente num mapa conta como zero.
func (s Snapshots) Stable(o Snapshots) bool {
	a, b := s.SPI, o.SPI
	if a.InitialTotalCents != b.InitialTotalCents ||
		a.HeldCents != b.HeldCents ||
		a.DuplicateSettlements != b.DuplicateSettlements ||
		a.OutboxPending != b.OutboxPending ||
		!sameMap(a.Reserves, b.Reserves) ||
		!sameMap(a.Transfers, b.Transfers) ||
		len(s.PSPs) != len(o.PSPs) {
		return false
	}
	for i := range s.PSPs {
		p, q := s.PSPs[i], o.PSPs[i]
		if p.ISPB != q.ISPB ||
			p.AccountsCount != q.AccountsCount ||
			p.CustomerBalanceCents != q.CustomerBalanceCents ||
			p.LedgerBalanceCents != q.LedgerBalanceCents ||
			p.OutboxPending != q.OutboxPending ||
			!sameMap(p.Outbound, q.Outbound) ||
			!sameMap(p.Inbound, q.Inbound) {
			return false
		}
	}
	return true
}

// sameMap compara dois mapas tratando chave ausente como valor zero.
func sameMap[K comparable, V comparable](a, b map[K]V) bool {
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	for k, v := range b {
		if a[k] != v {
			return false
		}
	}
	return true
}

// Lists são as listas completas (todas as páginas) do SPI e dos PSPs.
type Lists struct {
	Transfers []contracts.AuditTransfer
	// Payments é indexado por ISPB do PSP e traz OUT/INTERNAL e IN juntos.
	Payments map[string][]contracts.AuditPayment
}

// Snapshots lê o snapshot do SPI e o de cada PSP, em paralelo. Se qualquer
// fonte falhar devolve erro (com a causa de todas as que falharam).
func (c *Collector) Snapshots(ctx context.Context) (Snapshots, error) {
	out := Snapshots{PSPs: make([]contracts.PSPSnapshot, len(c.psps))}
	errs := make([]error, 1+len(c.psps))

	var wg sync.WaitGroup
	wg.Go(func() {
		errs[0] = getJSON(ctx, c.spi, pathSnapshot, nil, &out.SPI)
	})
	for i, p := range c.psps {
		wg.Go(func() {
			snap := &out.PSPs[i]
			if err := getJSON(ctx, p.endpoint, pathSnapshot, nil, snap); err != nil {
				errs[1+i] = err
				return
			}
			// Um snapshot de outro participante indica URL trocada na configuração.
			if snap.ISPB == "" {
				snap.ISPB = p.ispb
			} else if snap.ISPB != p.ispb {
				errs[1+i] = fmt.Errorf("%s: snapshot is for ispb %s", p.name, snap.ISPB)
			}
		})
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		return Snapshots{}, err
	}
	return out, nil
}

// Lists lê todas as páginas de transferências do SPI e de pagamentos (OUT e IN)
// de cada PSP, em paralelo.
func (c *Collector) Lists(ctx context.Context) (Lists, error) {
	errs := make([]error, 1+2*len(c.psps))
	outs := make([][]contracts.AuditPayment, len(c.psps))
	ins := make([][]contracts.AuditPayment, len(c.psps))
	var transfers []contracts.AuditTransfer

	var wg sync.WaitGroup
	wg.Go(func() {
		transfers, errs[0] = c.fetchTransfers(ctx)
	})
	for i, p := range c.psps {
		wg.Go(func() {
			outs[i], errs[1+2*i] = c.fetchPayments(ctx, p, "out")
		})
		wg.Go(func() {
			ins[i], errs[2+2*i] = c.fetchPayments(ctx, p, "in")
		})
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		return Lists{}, err
	}

	payments := make(map[string][]contracts.AuditPayment, len(c.psps))
	for i, p := range c.psps {
		payments[p.ispb] = append(outs[i], ins[i]...)
	}
	return Lists{Transfers: transfers, Payments: payments}, nil
}

// PingSPI verifica se o SPI responde (readiness do auditor).
func (c *Collector) PingSPI(ctx context.Context) error {
	var snap contracts.SPISnapshot
	return getJSON(ctx, c.spi, pathSnapshot, nil, &snap)
}

func (c *Collector) fetchTransfers(ctx context.Context) ([]contracts.AuditTransfer, error) {
	return paginate(ctx, c.spi, func(after string) ([]contracts.AuditTransfer, string, error) {
		var page contracts.TransferPage
		if err := getJSON(ctx, c.spi, pathTransfers, c.pageQuery("", after), &page); err != nil {
			return nil, "", err
		}
		return page.Items, page.Next, nil
	})
}

// fetchPayments lê todas as páginas de direction=out ou direction=in. A
// resposta de "out" traz OUT e INTERNAL; a de "in", só IN.
func (c *Collector) fetchPayments(ctx context.Context, p pspEndpoint, direction string) ([]contracts.AuditPayment, error) {
	return paginate(ctx, p.endpoint, func(after string) ([]contracts.AuditPayment, string, error) {
		var page contracts.AuditPage
		if err := getJSON(ctx, p.endpoint, pathPayments, c.pageQuery(direction, after), &page); err != nil {
			return nil, "", err
		}
		for i := range page.Items {
			item := &page.Items[i]
			switch direction {
			case "in":
				if item.Direction == "" {
					item.Direction = contracts.DirectionIn
				}
				if item.Direction != contracts.DirectionIn {
					return nil, "", fmt.Errorf("%s: direction=in page has a %s item (%s)", p.name, item.Direction, item.EndToEndID)
				}
			default:
				if item.Direction != contracts.DirectionOut && item.Direction != contracts.DirectionInternal {
					return nil, "", fmt.Errorf("%s: direction=out page has a %q item (%s)", p.name, item.Direction, item.EndToEndID)
				}
			}
		}
		return page.Items, page.Next, nil
	})
}

func (c *Collector) pageQuery(direction, after string) url.Values {
	q := url.Values{}
	if direction != "" {
		q.Set("direction", direction)
	}
	if after != "" {
		q.Set("after", after)
	}
	q.Set("limit", strconv.Itoa(c.pageSize))
	return q
}

// paginate segue o cursor Next até "" acumulando os itens. Um cursor que não
// avança (repetido) é erro: sem essa guarda uma fonte com defeito travaria o
// auditor num laço infinito.
func paginate[T any](ctx context.Context, ep endpoint, fetch func(after string) ([]T, string, error)) ([]T, error) {
	var all []T
	after := ""
	seen := map[string]bool{}
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		items, next, err := fetch(after)
		if err != nil {
			return nil, err
		}
		all = append(all, items...)
		if next == "" {
			return all, nil
		}
		if next == after || seen[next] {
			return nil, fmt.Errorf("%s: pagination cursor %q did not advance", ep.name, next)
		}
		seen[next] = true
		after = next
	}
}

// getJSON faz GET em ep.url+path e decodifica a resposta 200 em out.
func getJSON(ctx context.Context, ep endpoint, path string, query url.Values, out any) error {
	target := ep.url + path
	if len(query) > 0 {
		target += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return fmt.Errorf("%s: %w", ep.name, err)
	}
	req.Header.Set("Accept", "application/json")

	resp, err := ep.client.Do(req)
	if err != nil {
		return fmt.Errorf("%s: get %s: %w", ep.name, path, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("%s: get %s: status %d: %s", ep.name, path, resp.StatusCode, strings.TrimSpace(string(snippet)))
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxBodyBytes)).Decode(out); err != nil {
		return fmt.Errorf("%s: decode %s: %w", ep.name, path, err)
	}
	return nil
}

package testkit

import (
	"context"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"
)

// PreflightOptions escolhe as dependências extras que o conjunto de testes exige,
// além das sempre checadas (certificados, gateway, Keycloak e auditor).
type PreflightOptions struct {
	Toxiproxy bool // API do Toxiproxy e proxy antifraude
	Docker    bool // CLI do Docker com daemon ligado
	Kafka     bool // broker em localhost:19092
}

// Preflight verifica rapidamente se o ambiente do Compose está no ar. Quando
// algo falta, devolve um erro que começa com "ambiente fora do ar: rode make
// up" e lista cada verificação que falhou, para os testes falharem logo e com
// uma mensagem clara em vez de estourar timeouts.
func (e *Env) Preflight(ctx context.Context, opts PreflightOptions) error {
	type check struct {
		name string
		fn   func(context.Context) error
	}
	checks := []check{
		{"certificados mTLS", func(context.Context) error {
			if _, err := e.CAPool(); err != nil {
				return err
			}
			_, err := e.LoadCert(TesterCert)
			return err
		}},
		{"gateway " + e.GatewayURL + "/healthz", func(c context.Context) error {
			resp, err := Do(c, e.httpc, http.MethodGet, e.GatewayURL+"/healthz", nil, nil)
			if err != nil {
				return err
			}
			if resp.Status != http.StatusOK {
				return fmt.Errorf("unexpected response: %s", resp)
			}
			return nil
		}},
		{"keycloak " + e.TokenURL(), func(c context.Context) error {
			_, _, err := e.FetchToken(c, User("a", 1), e.Password)
			return err
		}},
		{"auditor " + e.API("auditor") + "/v1/report", func(c context.Context) error {
			_, err := e.Auditor(c, 0)
			return err
		}},
	}
	if opts.Toxiproxy {
		checks = append(checks, check{"toxiproxy " + e.ToxiproxyURL, func(c context.Context) error {
			proxies, err := e.Toxiproxy().Proxies(c)
			if err != nil {
				return err
			}
			if _, ok := proxies[ProxyAntifraude]; !ok {
				return fmt.Errorf("proxy %q not found", ProxyAntifraude)
			}
			return nil
		}})
	}
	if opts.Docker {
		checks = append(checks, check{"docker", func(c context.Context) error {
			return e.Docker().Available(c)
		}})
	}
	if opts.Kafka {
		checks = append(checks, check{"kafka " + strings.Join(e.KafkaBrokers, ","), func(c context.Context) error {
			k, err := e.NewKafka()
			if err != nil {
				return err
			}
			defer k.Close()
			return k.Ping(c)
		}})
	}

	failures := make([]string, len(checks))
	var wg sync.WaitGroup
	for i, c := range checks {
		wg.Add(1)
		go func() {
			defer wg.Done()
			cctx, cancel := context.WithTimeout(ctx, 8*time.Second)
			defer cancel()
			if err := c.fn(cctx); err != nil {
				failures[i] = fmt.Sprintf("%s: %v", c.name, err)
			}
		}()
	}
	wg.Wait()

	var failed []string
	for _, f := range failures {
		if f != "" {
			failed = append(failed, f)
		}
	}
	if len(failed) == 0 {
		return nil
	}
	sort.Strings(failed)
	return fmt.Errorf("ambiente fora do ar: rode make up\n  - %s", strings.Join(failed, "\n  - "))
}

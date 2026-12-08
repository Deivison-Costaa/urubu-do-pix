package testkit

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"sort"
	"strings"
	"sync"
	"time"
)

// netState guarda como um contêiner estava ligado à rede do Compose antes de
// ser desconectado. Ao reconectar é preciso refazer os aliases (o nome do
// serviço, usado pelos outros contêineres como DNS); sem eles o contêiner
// voltaria à rede, mas ninguém o acharia por "psp-b".
type netState struct {
	network string
	aliases []string
}

// Docker aciona o CLI do Docker (os.exec) sobre os contêineres do projeto Compose.
type Docker struct {
	env     *Env
	project string

	mu    sync.Mutex
	names map[string]string   // serviço -> nome do contêiner
	saved map[string]netState // serviço -> rede de onde foi desconectado
}

func newDocker(env *Env) *Docker {
	return &Docker{
		env:     env,
		project: env.ComposeProject,
		names:   make(map[string]string),
		saved:   make(map[string]netState),
	}
}

// run executa `docker <args>` e devolve a saída padrão. Em caso de erro, a
// mensagem inclui o stderr do docker.
func (d *Docker) run(ctx context.Context, args ...string) (string, error) {
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 2*time.Minute)
		defer cancel()
	}
	cmd := exec.CommandContext(ctx, "docker", args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("docker %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return strings.TrimSpace(stdout.String()), nil
}

// Available verifica se o CLI do Docker responde (daemon ligado).
func (d *Docker) Available(ctx context.Context) error {
	cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	_, err := d.run(cctx, "version", "--format", "{{.Server.Version}}")
	return err
}

// ContainerName devolve o nome do contêiner do serviço. Procura pelos rótulos
// do Compose (projeto + serviço) e, se o docker não responder, assume o
// padrão <projeto>-<serviço>-1.
func (d *Docker) ContainerName(service string) string {
	d.mu.Lock()
	if n, ok := d.names[service]; ok {
		d.mu.Unlock()
		return n
	}
	d.mu.Unlock()

	name := fmt.Sprintf("%s-%s-1", d.project, service)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	out, err := d.run(ctx, "ps", "-a",
		"--filter", "label=com.docker.compose.project="+d.project,
		"--filter", "label=com.docker.compose.service="+service,
		"--format", "{{.Names}}")
	if err == nil {
		if first, _, _ := strings.Cut(strings.TrimSpace(out), "\n"); strings.TrimSpace(first) != "" {
			name = strings.TrimSpace(first)
		}
	}
	d.mu.Lock()
	d.names[service] = name
	d.mu.Unlock()
	return name
}

// ContainerState é o resumo de `docker inspect` que os testes usam.
type ContainerState struct {
	ID      string
	Status  string // running, exited, paused...
	Running bool
	Health  string // "", starting, healthy, unhealthy
}

// inspectDoc é o subconjunto do JSON de `docker inspect` que interessa.
type inspectDoc struct {
	ID    string `json:"Id"`
	State struct {
		Status  string `json:"Status"`
		Running bool   `json:"Running"`
		Health  *struct {
			Status string `json:"Status"`
		} `json:"Health"`
	} `json:"State"`
	NetworkSettings struct {
		Networks map[string]struct {
			Aliases   []string `json:"Aliases"`
			IPAddress string   `json:"IPAddress"`
		} `json:"Networks"`
	} `json:"NetworkSettings"`
}

func (d *Docker) inspect(ctx context.Context, service string) (inspectDoc, error) {
	out, err := d.run(ctx, "inspect", d.ContainerName(service))
	if err != nil {
		return inspectDoc{}, err
	}
	return parseInspect(out)
}

func parseInspect(out string) (inspectDoc, error) {
	var docs []inspectDoc
	if err := json.Unmarshal([]byte(out), &docs); err != nil {
		return inspectDoc{}, fmt.Errorf("parse docker inspect output: %w", err)
	}
	if len(docs) != 1 {
		return inspectDoc{}, fmt.Errorf("docker inspect returned %d objects, want 1", len(docs))
	}
	return docs[0], nil
}

// State devolve o estado atual do contêiner do serviço.
func (d *Docker) State(ctx context.Context, service string) (ContainerState, error) {
	doc, err := d.inspect(ctx, service)
	if err != nil {
		return ContainerState{}, err
	}
	st := ContainerState{ID: doc.ID, Status: doc.State.Status, Running: doc.State.Running}
	if doc.State.Health != nil {
		st.Health = doc.State.Health.Status
	}
	return st, nil
}

// IsRunning informa se o contêiner do serviço está em execução.
func (d *Docker) IsRunning(ctx context.Context, service string) bool {
	st, err := d.State(ctx, service)
	return err == nil && st.Running
}

// Kill envia SIGKILL ao contêiner (queda abrupta, sem desligamento limpo).
func (d *Docker) Kill(ctx context.Context, service string) error {
	_, err := d.run(ctx, "kill", d.ContainerName(service))
	return err
}

// Start inicia um contêiner parado.
func (d *Docker) Start(ctx context.Context, service string) error {
	_, err := d.run(ctx, "start", d.ContainerName(service))
	return err
}

// Restart reinicia o contêiner (SIGTERM, 10 s de tolerância, e start).
func (d *Docker) Restart(ctx context.Context, service string) error {
	_, err := d.run(ctx, "restart", "-t", "10", d.ContainerName(service))
	return err
}

// pickNetwork escolhe a rede do projeto entre as do contêiner: a forçada
// (override), a que se chama como o projeto ou começa com "<projeto>_" ou, se
// houver só uma, ela.
func pickNetwork(project, override string, networks []string) (string, error) {
	sort.Strings(networks)
	if override != "" {
		for _, n := range networks {
			if n == override {
				return n, nil
			}
		}
		return "", fmt.Errorf("container is not attached to network %q (attached: %v)", override, networks)
	}
	for _, n := range networks {
		if n == project || strings.HasPrefix(n, project+"_") {
			return n, nil
		}
	}
	if len(networks) == 1 {
		return networks[0], nil
	}
	return "", fmt.Errorf("cannot tell which network belongs to project %q (attached: %v)", project, networks)
}

// NetworkDisconnect tira o contêiner da rede do Compose (partição de rede
// total para o serviço). Guarda os aliases para NetworkConnect refazê-los.
func (d *Docker) NetworkDisconnect(ctx context.Context, service string) error {
	doc, err := d.inspect(ctx, service)
	if err != nil {
		return err
	}
	names := make([]string, 0, len(doc.NetworkSettings.Networks))
	for n := range doc.NetworkSettings.Networks {
		names = append(names, n)
	}
	network, err := pickNetwork(d.project, d.env.ComposeNetwork, names)
	if err != nil {
		return fmt.Errorf("%s: %w", service, err)
	}

	var aliases []string
	for _, a := range doc.NetworkSettings.Networks[network].Aliases {
		// O id curto do contêiner é recriado pelo docker; só o resto é nosso.
		if strings.HasPrefix(doc.ID, a) {
			continue
		}
		aliases = append(aliases, a)
	}
	if len(aliases) == 0 {
		aliases = []string{service}
	}

	if _, err := d.run(ctx, "network", "disconnect", network, d.ContainerName(service)); err != nil {
		return err
	}
	d.mu.Lock()
	d.saved[service] = netState{network: network, aliases: aliases}
	d.mu.Unlock()
	return nil
}

// NetworkConnect devolve o contêiner à rede de onde NetworkDisconnect o tirou,
// com os mesmos aliases. Se o serviço não estiver desconectado por este
// objeto, tenta a rede do projeto com o nome do serviço como alias. É
// idempotente: já estar conectado não é erro.
func (d *Docker) NetworkConnect(ctx context.Context, service string) error {
	d.mu.Lock()
	st, ok := d.saved[service]
	d.mu.Unlock()
	if !ok {
		doc, err := d.inspect(ctx, service)
		if err != nil {
			return err
		}
		if len(doc.NetworkSettings.Networks) > 0 {
			return nil // ainda ligado a alguma rede: nada a fazer
		}
		network := d.env.ComposeNetwork
		if network == "" {
			network = d.project
		}
		st = netState{network: network, aliases: []string{service}}
	}
	args := []string{"network", "connect"}
	for _, a := range st.aliases {
		args = append(args, "--alias", a)
	}
	args = append(args, st.network, d.ContainerName(service))
	if _, err := d.run(ctx, args...); err != nil && !strings.Contains(err.Error(), "already exists") {
		return err
	}
	d.mu.Lock()
	delete(d.saved, service)
	d.mu.Unlock()
	return nil
}

// RestoreAll reconecta à rede todo contêiner que este objeto desconectou e
// ainda não reconectou. Usado nas limpezas dos testes de caos.
func (d *Docker) RestoreAll(ctx context.Context) error {
	d.mu.Lock()
	services := make([]string, 0, len(d.saved))
	for s := range d.saved {
		services = append(services, s)
	}
	d.mu.Unlock()
	var errs []error
	for _, s := range services {
		if err := d.NetworkConnect(ctx, s); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// WaitHealthy espera o contêiner estar em execução e, se tiver healthcheck,
// healthy. Contêiner sem healthcheck vale como saudável quando em execução.
func (d *Docker) WaitHealthy(ctx context.Context, service string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	var last string
	for {
		st, err := d.State(ctx, service)
		switch {
		case err != nil:
			last = err.Error()
		case st.Running && (st.Health == "" || st.Health == "healthy"):
			return nil
		default:
			last = fmt.Sprintf("status=%s health=%q", st.Status, st.Health)
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("%s not healthy after %s (%s)", service, timeout, last)
		}
		if err := sleepCtx(ctx, 500*time.Millisecond); err != nil {
			return err
		}
	}
}

// WaitReady espera o contêiner ficar saudável e, para os serviços que expõem
// ops no host, /readyz responder 200.
func (e *Env) WaitReady(ctx context.Context, service string, timeout time.Duration) error {
	start := time.Now()
	if err := e.Docker().WaitHealthy(ctx, service, timeout); err != nil {
		return err
	}
	svc, ok := e.Services[service]
	if !ok || svc.OpsURL == "" {
		return nil
	}
	for {
		resp, err := Do(ctx, e.httpc, "GET", svc.OpsURL+"/readyz", nil, nil)
		if err == nil && resp.Status == 200 {
			return nil
		}
		if time.Since(start) > timeout {
			if err != nil {
				return fmt.Errorf("%s /readyz not ready after %s: %w", service, timeout, err)
			}
			return fmt.Errorf("%s /readyz not ready after %s: %s", service, timeout, resp)
		}
		if err := sleepCtx(ctx, 500*time.Millisecond); err != nil {
			return err
		}
	}
}

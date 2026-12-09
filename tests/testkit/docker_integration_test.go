package testkit

import (
	"context"
	"net"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// dockerITImage é uma imagem pequena já usada pelo projeto (o redis responde PONG).
const dockerITImage = "redis:8.8.3-alpine"

func dockerCLI(t *testing.T, args ...string) string {
	t.Helper()
	out, err := exec.Command("docker", args...).CombinedOutput()
	require.NoError(t, err, "docker %s: %s", strings.Join(args, " "), out)
	return strings.TrimSpace(string(out))
}

func dockerOK(args ...string) bool {
	return exec.Command("docker", args...).Run() == nil
}

// TestDockerHelpersAgainstRealContainer valida, com um contêiner descartável,
// as suposições dos testes de caos: a partição de rede some com o DNS do serviço,
// a reconexão restaura o alias do Compose e a porta publicada no host volta.
// Só roda com TESTKIT_DOCKER=1 (precisa do daemon e da imagem redis local).
func TestDockerHelpersAgainstRealContainer(t *testing.T) {
	if os.Getenv("TESTKIT_DOCKER") != "1" {
		t.Skip("defina TESTKIT_DOCKER=1 para testar os auxiliares do Docker contra um contêiner real")
	}
	project := "tkit" + RandomSuffix(3)
	container := project + "-svc-1"

	dockerCLI(t, "network", "create", project)
	t.Cleanup(func() { _ = exec.Command("docker", "network", "rm", project).Run() })
	dockerCLI(t, "run", "-d", "--name", container, "--network", project, "--network-alias", "svc",
		"--label", "com.docker.compose.project="+project, "--label", "com.docker.compose.service=svc",
		"-p", "127.0.0.1::6379", dockerITImage)
	t.Cleanup(func() { _ = exec.Command("docker", "rm", "-f", container).Run() })

	hostPort := strings.TrimSpace(dockerCLI(t, "port", container, "6379/tcp"))
	_, port, err := net.SplitHostPort(strings.Split(hostPort, "\n")[0])
	require.NoError(t, err, hostPort)
	hostAddr := "127.0.0.1:" + port

	env := NewEnv()
	env.ComposeProject = project
	env.ComposeNetwork = ""
	d := env.Docker()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	require.NoError(t, d.Available(ctx))
	assert.Equal(t, container, d.ContainerName("svc"), "descoberta pelos rótulos do Compose")
	require.NoError(t, d.WaitHealthy(ctx, "svc", 30*time.Second))

	// pingFromPeer tenta resolver "svc" e falar com ele a partir de outro contêiner da rede.
	pingFromPeer := func() bool {
		return dockerOK("run", "--rm", "--network", project, dockerITImage, "redis-cli", "-h", "svc", "ping")
	}
	// A porta publicada pode aceitar TCP mesmo sem o contêiner (proxy do Docker
	// Desktop), então o teste pede um PING ao redis e espera o PONG.
	hostReachable := func() bool {
		c, err := net.DialTimeout("tcp", hostAddr, 2*time.Second)
		if err != nil {
			return false
		}
		defer c.Close()
		_ = c.SetDeadline(time.Now().Add(2 * time.Second))
		if _, err := c.Write([]byte("PING\r\n")); err != nil {
			return false
		}
		buf := make([]byte, 16)
		n, err := c.Read(buf)
		return err == nil && strings.HasPrefix(string(buf[:n]), "+PONG")
	}

	require.Eventually(t, pingFromPeer, 30*time.Second, time.Second, "antes da partição o serviço deve responder pelo alias")
	require.True(t, hostReachable(), "antes da partição a porta publicada deve responder")

	// Partição: o alias deixa de resolver e a porta do host cai.
	require.NoError(t, d.NetworkDisconnect(ctx, "svc"))
	assert.False(t, pingFromPeer(), "desconectado: o alias svc não pode responder")
	assert.False(t, hostReachable(), "desconectado: a porta publicada não deveria responder")

	// Reconexão: alias e porta voltam.
	require.NoError(t, d.NetworkConnect(ctx, "svc"))
	assert.Eventually(t, pingFromPeer, 30*time.Second, time.Second, "reconectado: o alias svc deve voltar a resolver")
	assert.True(t, hostReachable(), "reconectado: a porta publicada no host deveria voltar (senão reiniciar o contêiner)")

	// Idempotência e RestoreAll.
	require.NoError(t, d.NetworkConnect(ctx, "svc"))
	require.NoError(t, d.NetworkDisconnect(ctx, "svc"))
	require.NoError(t, d.RestoreAll(ctx))
	assert.Eventually(t, pingFromPeer, 30*time.Second, time.Second)

	// kill / start / restart / WaitHealthy.
	require.NoError(t, d.Kill(ctx, "svc"))
	assert.False(t, d.IsRunning(ctx, "svc"))
	require.NoError(t, d.Start(ctx, "svc"))
	require.NoError(t, d.WaitHealthy(ctx, "svc", 30*time.Second))
	require.NoError(t, d.Restart(ctx, "svc"))
	require.NoError(t, d.WaitHealthy(ctx, "svc", 30*time.Second))
	assert.True(t, d.IsRunning(ctx, "svc"))
}

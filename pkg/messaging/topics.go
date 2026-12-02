package messaging

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/Deivison-Costaa/urubu-do-pix/pkg/contracts"
	"github.com/twmb/franz-go/pkg/kadm"
	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kgo"
)

const (
	// ensureAttemptTimeout limita cada rodada de criação, para que um broker
	// que não responde não prenda a espera inteira numa única requisição.
	ensureAttemptTimeout = 10 * time.Second
	ensureBackoffBase    = 200 * time.Millisecond
	ensureBackoffMax     = 2 * time.Second
)

// EnvPartitions permite subir o número de partições dos tópicos criados por
// EnsureTopics. A partição é a unidade de paralelismo do consumidor (uma
// goroutine por partição, em ordem): com 12 partições, um tópico é consumido
// por no máximo 12 workers, não importa quantas réplicas o serviço tenha. Só
// vale na criação; tópicos que já existem não mudam.
const EnvPartitions = "KAFKA_PARTITIONS"

// DefaultPartitions devolve KAFKA_PARTITIONS, se válido, ou contracts.DefaultPartitions.
func DefaultPartitions() int32 {
	if v := strings.TrimSpace(os.Getenv(EnvPartitions)); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 1 && n <= 1024 {
			return int32(n) //nolint:gosec // n já foi limitado a 1..1024 na linha acima
		}
	}
	return contracts.DefaultPartitions
}

// TopicSpec descreve um tópico a garantir.
type TopicSpec struct {
	Name              string
	Partitions        int32 // 0 = DefaultPartitions() (env KAFKA_PARTITIONS ou contracts.DefaultPartitions)
	ReplicationFactor int16 // 0 = 1
}

// normalize aplica os padrões e valida a especificação.
func (s TopicSpec) normalize() (TopicSpec, error) {
	if strings.TrimSpace(s.Name) == "" {
		return s, errors.New("messaging: topic name is required")
	}
	if s.Partitions < 0 {
		return s, fmt.Errorf("messaging: topic %s has negative partitions", s.Name)
	}
	if s.ReplicationFactor < 0 {
		return s, fmt.Errorf("messaging: topic %s has negative replication factor", s.Name)
	}
	if s.Partitions == 0 {
		s.Partitions = DefaultPartitions()
	}
	if s.ReplicationFactor == 0 {
		s.ReplicationFactor = 1
	}
	return s, nil
}

// EnsureTopics cria os tópicos que ainda não existem. É idempotente: um tópico
// que já existe conta como sucesso (sem alterar partições ou réplicas).
//
// Enquanto o broker não responder (os serviços sobem antes de o Redpanda ficar
// pronto) ou devolver um erro transitório, tenta de novo com backoff
// exponencial até ctx expirar. Erros que repetir não resolve, como nome de
// tópico inválido ou fator de replicação impossível, voltam na hora.
func EnsureTopics(ctx context.Context, brokers []string, specs ...TopicSpec) error {
	if len(specs) == 0 {
		return nil
	}
	if len(brokers) == 0 {
		return errors.New("messaging: at least one broker is required")
	}
	pending := make([]TopicSpec, 0, len(specs))
	seen := make(map[string]struct{}, len(specs))
	for _, s := range specs {
		s, err := s.normalize()
		if err != nil {
			return err
		}
		if _, dup := seen[s.Name]; dup {
			continue
		}
		seen[s.Name] = struct{}{}
		pending = append(pending, s)
	}

	adm, err := kadm.NewOptClient(
		kgo.SeedBrokers(brokers...),
		kgo.ClientID("messaging-ensure-topics"),
	)
	if err != nil {
		return fmt.Errorf("messaging: create admin client: %w", err)
	}
	defer adm.Close()

	var lastErr error
	for attempt := 1; ; attempt++ {
		var fatal error
		pending, lastErr, fatal = ensureRound(ctx, adm, pending)
		if fatal != nil {
			return fatal
		}
		if len(pending) == 0 {
			return nil
		}
		if !sleepCtx(ctx, retryDelay(ensureBackoffBase, ensureBackoffMax, attempt, jitterFrac())) {
			return fmt.Errorf("messaging: ensure topics %s: %w (last error: %w)", topicNames(pending), ctx.Err(), lastErr)
		}
	}
}

// ensureRound tenta criar os tópicos pendentes e devolve os que ainda faltam
// com o último erro transitório. fatal é um erro que não adianta repetir.
func ensureRound(ctx context.Context, adm *kadm.Client, pending []TopicSpec) (left []TopicSpec, lastErr, fatal error) {
	rctx, cancel := context.WithTimeout(ctx, ensureAttemptTimeout)
	defer cancel()

	for _, s := range pending {
		_, err := adm.CreateTopic(rctx, s.Partitions, s.ReplicationFactor, nil, s.Name)
		switch {
		case err == nil, errors.Is(err, kerr.TopicAlreadyExists):
			// criado agora ou já existia
		case isFatalTopicError(err):
			return nil, err, fmt.Errorf("messaging: create topic %s: %w", s.Name, err)
		default:
			lastErr = err
			left = append(left, s)
		}
	}
	return left, lastErr, nil
}

// isFatalTopicError informa se o erro de criação de tópico é definitivo.
// Erros de rede e de contexto não são: significam apenas que o broker ainda
// não está pronto.
func isFatalTopicError(err error) bool {
	switch {
	case errors.Is(err, kerr.InvalidTopicException),
		errors.Is(err, kerr.InvalidPartitions),
		errors.Is(err, kerr.InvalidReplicationFactor),
		errors.Is(err, kerr.InvalidConfig),
		errors.Is(err, kerr.InvalidRequest),
		errors.Is(err, kerr.PolicyViolation),
		errors.Is(err, kerr.TopicAuthorizationFailed),
		errors.Is(err, kerr.ClusterAuthorizationFailed),
		errors.Is(err, kerr.SaslAuthenticationFailed):
		return true
	}
	return false
}

func topicNames(specs []TopicSpec) string {
	names := make([]string, len(specs))
	for i, s := range specs {
		names[i] = s.Name
	}
	return strings.Join(names, ",")
}

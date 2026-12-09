// Package messaging encapsula o cliente Kafka (franz-go) usado com o Redpanda:
// produtor idempotente, consumidor at-least-once com retry e DLQ, criação de
// tópicos e propagação do contexto de trace pelos cabeçalhos dos registros.
package messaging

// Record é um registro a produzir. É o tipo compartilhado entre o produtor e a
// outbox (pkg/outbox), que o persiste e depois o entrega ao produtor.
type Record struct {
	Topic   string
	Key     string
	Value   []byte
	Headers map[string]string
}

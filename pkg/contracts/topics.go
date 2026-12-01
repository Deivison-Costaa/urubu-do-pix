package contracts

// Tópicos Kafka (Redpanda). A chave de todo registro é o EndToEndID, o que
// garante a ordem das mensagens de um mesmo pagamento dentro de cada tópico.
const (
	// TopicOrders leva PaymentOrder do PSP pagador para o SPI.
	TopicOrders = "pix.orders"
	// TopicResponses leva CreditResponse do PSP recebedor para o SPI.
	TopicResponses = "pix.responses"
	// TopicPSPPrefix + ISPB leva CreditRequest e SettlementNotice do SPI para cada PSP.
	TopicPSPPrefix = "pix.psp."
	// DLQSuffix é acrescentado ao tópico de origem para formar a fila de mensagens mortas.
	DLQSuffix = ".dlq"

	// DefaultPartitions é o número de partições dos tópicos de negócio.
	DefaultPartitions = 12
)

// PSPTopic devolve o tópico de entrada de um PSP.
func PSPTopic(ispb string) string { return TopicPSPPrefix + ispb }

// DLQTopic devolve a fila de mensagens mortas de um tópico.
func DLQTopic(topic string) string { return topic + DLQSuffix }

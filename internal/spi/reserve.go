package spi

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// ReserveShards é em quantas linhas (shards) o saldo de cada participante é
// dividido na tabela reserve_shards. É FIXO: o mesmo 16 está no CHECK da
// migração 0002 (shard < 16) e no bootstrap. Mudá-lo exige uma nova migração
// que redistribua os saldos, nunca só trocar esta constante.
const ReserveShards = 16

// # Hot-account sharding (por que a reserva tem 16 linhas)
//
// Todo pagamento mexe na reserva de um participante: o HOLD debita a do
// pagador, o SETTLE credita a do recebedor, o RELEASE devolve à do pagador. Com
// uma linha por participante, cada um desses UPDATEs trava a linha até o COMMIT
// (que inclui o fsync do WAL, 2 a 3 ms no Docker Desktop). Duas transações que
// mexem na mesma linha NUNCA andam juntas: a segunda espera a primeira
// terminar. O teto era ~1 / (tempo do commit) ≈ 170 tx/s por participante, não
// importa quantas conexões ou CPUs haja. É a "conta quente" (hot account).
//
// A saída é a mesma de um contador distribuído: espalhar a escrita. O saldo do
// participante vira a soma de 16 linhas independentes e cada transação escolhe
// UMA delas (por hash do EndToEndID, então uma ordem repetida cai no mesmo
// shard e transações diferentes se espalham de forma uniforme). Duas
// transações só disputam lock se caírem no mesmo shard: com 16 shards, ~1/16 das
// vezes. A vazão sobe quase 16x.
//
// O custo é o caso em que NENHUM shard sozinho cobre o valor, embora a soma
// cubra (o dinheiro está espalhado em fatias menores que o pagamento). Aí o
// HOLD precisa juntar vários shards: é o "caminho lento", que trava todos os
// shards do participante, em ordem. É raro (exige uma reserva quase esgotada
// ou um pagamento enorme perto do saldo) e correto por construção.
//
// # Ordem de locks (prova de que não há deadlock)
//
// Ordene todos os shards do sistema por (ispb, shard); chame isso de posto
// (rank) do shard. As únicas transações que seguram ou esperam locks de
// reserve_shards, e como:
//
//   - HOLD, caminho rápido: UM comando que escolhe e debita um shard com
//     SELECT ... FOR UPDATE SKIP LOCKED. SKIP LOCKED pula os shards que outra
//     transação está segurando em vez de esperar por eles, então o caminho
//     rápido NUNCA espera por um lock de reserva (sem espera não existe aresta
//     no grafo de espera, logo não há ciclo que o inclua). Ele pode terminar
//     segurando mais de um shard (ver "Locks vazados" abaixo), mas como não
//     espera depois, isso é inofensivo.
//   - SETTLE e RELEASE (aceite, recusa): UM shard, o do hash do EndToEndID, e é
//     o último comando antes do COMMIT. Espera, mas não segura nenhum outro
//     shard enquanto espera.
//   - HOLD, espera de um shard: se o caminho rápido não achou shard livre, mas
//     esperar UM shard (o do hash) resolve, o HOLD espera só esse lock, sem
//     segurar nenhum outro (veja holdWaitSQL). Esperar um lock sem segurar
//     outro não cria aresta de ciclo, como o SETTLE.
//   - HOLD, caminho lento: TODOS os shards do participante, em ordem crescente
//     de shard (SELECT ... ORDER BY shard FOR UPDATE). Espera segurando só
//     shards de posto menor que o que espera.
//   - Varredura de prazo: um shard por par (ispb, shard) afetado, aplicados em
//     ordem crescente de (ispb, shard) (reserveDeltas.apply). Idem.
//
// Regra comum: quem espera pelo shard de posto r segura apenas shards de posto
// menor que r (ou nenhum). Suponha um ciclo T1 espera T2 espera ... Tn espera
// T1. Se T1 espera o shard r1, que T2 segura, e T2 espera o shard r2, então r1 <
// r2 (T2 segura r1 e só espera por posto maior). Seguindo o ciclo, r1 < r2 < ...
// < rn < r1: absurdo. Os locks das linhas de transferência vêm ANTES de qualquer
// shard (e a varredura os toma com SKIP LOCKED, então não espera por eles), e a
// inbox só é disputada por entregas repetidas da mesma mensagem, que nada mais
// seguram. Logo o grafo de espera não tem ciclo.
//
// # Locks vazados (por que o caminho rápido usa um SAVEPOINT)
//
// Um achado do teste de deadlock (TestShardedReserveHasNoDeadlocks): no READ
// COMMITTED, se uma linha muda entre o instante em que o comando a leu e o
// instante em que ele a travou, o PostgreSQL trava a versão nova, reavalia o
// WHERE e, se ele já não vale (por exemplo, o saldo caiu abaixo do valor),
// descarta a linha MAS MANTÉM O LOCK até o fim da transação. A primeira versão
// deste código tentava os shards um a um com UPDATE ... WHERE balance >= valor,
// e uma tentativa "sem saldo" que tivesse esperado um lock acabava segurando
// aquele shard; a rotação circular (15 -> 0) então esperava por shards menores
// segurando maiores, e 72 deadlocks apareceram em 600 ordens. Com SKIP LOCKED o
// caminho rápido não espera mais, mas ainda pode vazar um lock desses; para o
// caminho lento começar SEM segurar shard algum (a premissa da regra acima),
// o caminho rápido roda sob um SAVEPOINT e, se não achou shard, o caminho lento
// começa com ROLLBACK TO SAVEPOINT, que libera os locks de linha adquiridos
// depois dele. O SAVEPOINT viaja no mesmo pipeline do comando (uma ida e volta
// só) e não precisa de RELEASE: o COMMIT o resolve.
//
// db.WithTx ainda refaz uma transação que o PostgreSQL abortasse por deadlock,
// mas aqui isso não deve acontecer: TestShardedReserveHasNoDeadlocks confere
// que pg_stat_database.deadlocks continua em zero sob carga pesada.

// shardOf escolhe o shard de um EndToEndID: um hash dele módulo shards.
//
// Tem que ser determinístico (a mesma ordem sempre cai no mesmo shard, e o
// RELEASE devolve o dinheiro ao shard de onde o HOLD o tirou) e espalhar bem
// ids parecidos. O EndToEndID tem um prefixo quase igual ('E' + ISPB + minuto),
// então um hash fraco (por exemplo, só o último caractere) concentraria
// tudo em poucos shards. FNV-1a mistura todos os bytes; o fmix32 do Murmur3
// no final espalha os bits (os bits baixos do FNV, que são os que o módulo
// usa, são os mais fracos).
func shardOf(endToEndID string, shards int) int {
	if shards <= 1 {
		return 0
	}
	h := uint32(2166136261)
	for i := 0; i < len(endToEndID); i++ {
		h ^= uint32(endToEndID[i])
		h *= 16777619
	}
	h ^= h >> 16
	h *= 0x85ebca6b
	h ^= h >> 13
	h *= 0xc2b2ae35
	h ^= h >> 16
	return int(h % uint32(shards)) //nolint:gosec // shards é ReserveShards (16): cabe em uint32
}

// holdPath diz por qual caminho um HOLD foi aprovado (rótulo da métrica
// spi_reserve_holds_total).
type holdPath string

const (
	holdFast holdPath = "fast" // um único shard cobriu o valor
	holdSlow holdPath = "slow" // o valor foi juntado de vários shards
	// holdWait: todos os shards que cobrem o valor estavam travados por outras
	// transações; o HOLD esperou o lock do shard do hash (ver holdWaitSQL).
	holdWait holdPath = "wait"
)

// holdFastSQL escolhe e debita, num único comando, o primeiro shard (em
// sequência circular a partir do shard do hash) que está livre e cobre o valor,
// e registra o lançamento HOLD no razão.
//
//	$1 EndToEndID   $2 ISPB   $3 valor   $4 shard inicial   $5 número de shards
//
// A CTE pick trava a linha escolhida com FOR UPDATE SKIP LOCKED: shards que
// outra transação segura são pulados, sem espera. Só então o UPDATE debita. O
// MATERIALIZED garante que o PostgreSQL execute (e trave) a seleção uma vez, e o
// "balance_cents >= valor" repetido no UPDATE é só um cinto de segurança (o
// CHECK da tabela é a rede final). Se nenhuma linha serve, nada é inserido e o
// RowsAffected é 0.
const holdFastSQL = `
WITH pick AS MATERIALIZED (
    SELECT shard
      FROM reserve_shards
     WHERE ispb = $2 AND balance_cents >= $3::bigint
     ORDER BY (shard - $4::int + $5::int) % $5::int
     LIMIT 1
       FOR UPDATE SKIP LOCKED
), debited AS (
    UPDATE reserve_shards r
       SET balance_cents = r.balance_cents - $3::bigint, updated_at = clock_timestamp()
      FROM pick
     WHERE r.ispb = $2 AND r.shard = pick.shard AND r.balance_cents >= $3::bigint
 RETURNING r.ispb
)
INSERT INTO ledger_entries (end_to_end_id, ispb, delta_cents, kind)
SELECT $1::text, ispb, -$3::bigint, 'HOLD' FROM debited`

// holdWaitSQL é o HOLD que ESPERA o lock do shard do hash do EndToEndID ($4),
// sem SKIP LOCKED, e o debita se ele cobre o valor. Só roda depois de o
// caminho rápido não achar shard livre e do ROLLBACK TO SAVEPOINT: nessa hora a
// transação não segura lock de shard algum, então esperar por UM shard não
// cria ciclo (mesma regra do SETTLE e do RELEASE). Se o shard não cobre o
// valor depois da espera, o READ COMMITTED descarta a linha mas MANTÉM o lock,
// por isso o chamador volta ao savepoint antes do caminho lento.
//
//	$1 EndToEndID   $2 ISPB   $3 valor   $4 shard do hash
const holdWaitSQL = `
WITH pick AS MATERIALIZED (
    SELECT shard
      FROM reserve_shards
     WHERE ispb = $2 AND shard = $4::int AND balance_cents >= $3::bigint
       FOR UPDATE
), debited AS (
    UPDATE reserve_shards r
       SET balance_cents = r.balance_cents - $3::bigint, updated_at = clock_timestamp()
      FROM pick
     WHERE r.ispb = $2 AND r.shard = pick.shard AND r.balance_cents >= $3::bigint
 RETURNING r.ispb
)
INSERT INTO ledger_entries (end_to_end_id, ispb, delta_cents, kind)
SELECT $1::text, ispb, -$3::bigint, 'HOLD' FROM debited`

// holdSingleRowSQL é o HOLD de quando só existe um shard (shards == 1): o
// UPDATE de sempre, que espera o lock da linha. Não é usado em produção
// (ReserveShards = 16): existe para o benchmark reproduzir exatamente o
// comportamento anterior à partição, de uma linha por participante.
const holdSingleRowSQL = `
WITH debited AS (
    UPDATE reserve_shards
       SET balance_cents = balance_cents - $3::bigint, updated_at = clock_timestamp()
     WHERE ispb = $2 AND shard = 0 AND balance_cents >= $3::bigint
 RETURNING ispb
)
INSERT INTO ledger_entries (end_to_end_id, ispb, delta_cents, kind)
SELECT $1::text, ispb, -$3::bigint, 'HOLD' FROM debited`

// holdSavepoint é o savepoint sob o qual o caminho rápido roda (ver "Locks
// vazados").
const holdSavepoint = "reserve_hold"

// holdReserve bloqueia amount na reserva do pagador (ispb) e registra o
// lançamento HOLD no razão (um por transferência, por ISPB, sem shard).
// held=false significa reserva insuficiente: a SOMA dos shards não cobre o
// valor (ou o participante não tem reserva); nada mudou.
//
// Caminho rápido: começa no shard do hash do EndToEndID e, se ele não tem
// saldo (ou está travado por outra transação), segue para os próximos em
// sequência circular, tudo num único comando (holdFastSQL).
//
// Caminho lento: nenhum shard livre cobre sozinho, mas a soma pode cobrir; ver
// holdAcrossShards.
func holdReserve(ctx context.Context, tx pgx.Tx, endToEndID, ispb string, amount int64, shards int) (held bool, path holdPath, err error) {
	if shards <= 1 {
		tag, err := tx.Exec(ctx, holdSingleRowSQL, endToEndID, ispb, amount)
		if err != nil {
			return false, "", fmt.Errorf("hold reserve of %s for %s: %w", ispb, endToEndID, err)
		}
		return tag.RowsAffected() == 1, holdFast, nil
	}

	start := shardOf(endToEndID, shards)
	var batch pgx.Batch
	batch.Queue("SAVEPOINT " + holdSavepoint)
	batch.Queue(holdFastSQL, endToEndID, ispb, amount, start, shards)
	results := tx.SendBatch(ctx, &batch)
	var debited int64
	_, err = results.Exec() // SAVEPOINT
	if err == nil {
		var tag pgconn.CommandTag
		if tag, err = results.Exec(); err == nil { // o HOLD de um shard
			debited = tag.RowsAffected()
		}
	}
	if closeErr := results.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return false, "", fmt.Errorf("hold reserve of %s for %s: %w", ispb, endToEndID, err)
	}
	if debited == 1 {
		return true, holdFast, nil
	}

	// Nenhum shard livre cobriu o valor. Solta qualquer lock que o comando
	// tenha deixado para trás.
	if _, err := tx.Exec(ctx, "ROLLBACK TO SAVEPOINT "+holdSavepoint); err != nil {
		return false, "", fmt.Errorf("release reserve locks of %s for %s: %w", ispb, endToEndID, err)
	}

	// "Nenhum shard LIVRE" não quer dizer "nenhum shard com saldo": com muita
	// concorrência (muitas réplicas e conexões) os 16 shards do participante
	// ficam travados ao mesmo tempo, e ir direto ao caminho lento travaria todos
	// eles de uma vez, parando o participante (medido: 12% dos HOLDs, comboio de
	// 50 sessões em Lock:tuple, ver docs/arquitetura/autoscaling.md). Antes, tenta
	// esperar o lock de UM shard, o do hash: o HOLD não segura nenhum outro.
	tag, err := tx.Exec(ctx, holdWaitSQL, endToEndID, ispb, amount, start)
	if err != nil {
		return false, "", fmt.Errorf("hold reserve of %s for %s (wait): %w", ispb, endToEndID, err)
	}
	if tag.RowsAffected() == 1 {
		return true, holdWait, nil
	}
	// O shard do hash não cobre sozinho (ou perdeu o saldo durante a espera, e o
	// lock vazou): volta ao savepoint e segue para o caminho lento sem segurar shard.
	if _, err := tx.Exec(ctx, "ROLLBACK TO SAVEPOINT "+holdSavepoint); err != nil {
		return false, "", fmt.Errorf("release reserve locks of %s for %s: %w", ispb, endToEndID, err)
	}
	held, err = holdAcrossShards(ctx, tx, endToEndID, ispb, amount, shards, start)
	if err != nil || !held {
		return false, "", err
	}
	return true, holdSlow, nil
}

// holdAcrossShards é o caminho lento do HOLD: junta o valor de vários shards.
// Começa sem segurar nenhum shard (ver "Locks vazados").
//
//  1. Soma os saldos SEM travar nada. Se nem a soma cobre, é a rejeição por
//     reserva insuficiente, e sai sem segurar lock algum (rejeições em massa de
//     uma reserva esgotada não podem parar o participante inteiro).
//  2. A soma cobre: trava TODOS os shards do participante em ordem de shard
//     (SELECT ... ORDER BY shard FOR UPDATE). É a ordem global que evita
//     deadlock com a varredura de prazo e com outro caminho lento.
//  3. Com os shards travados os saldos são definitivos (ninguém mais os
//     altera): planeja o débito e, se a soma mudou para menos entre o passo 1 e o
//     2 (outro HOLD levou o dinheiro), rejeita. Nesse caso raro os locks só
//     soltam no fim da transação, o que é aceitável.
//  4. Debita os shards em sequência circular a partir do shard do hash, cada um
//     até o que tem, até juntar o valor. Um único UPDATE aplica todos.
//  5. O lançamento HOLD no razão é um só, pelo valor total.
func holdAcrossShards(ctx context.Context, tx pgx.Tx, endToEndID, ispb string, amount int64, shards, start int) (bool, error) {
	var total int64
	if err := tx.QueryRow(ctx,
		`SELECT COALESCE(sum(balance_cents), 0)::bigint FROM reserve_shards WHERE ispb = $1`, ispb).Scan(&total); err != nil {
		return false, fmt.Errorf("sum reserve of %s for %s: %w", ispb, endToEndID, err)
	}
	if total < amount {
		return false, nil
	}

	rows, err := tx.Query(ctx,
		`SELECT shard, balance_cents FROM reserve_shards WHERE ispb = $1 ORDER BY shard FOR UPDATE`, ispb)
	if err != nil {
		return false, fmt.Errorf("lock reserve shards of %s for %s: %w", ispb, endToEndID, err)
	}
	balances, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (shardBalance, error) {
		var b shardBalance
		err := row.Scan(&b.shard, &b.cents)
		return b, err
	})
	if err != nil {
		return false, fmt.Errorf("lock reserve shards of %s for %s: %w", ispb, endToEndID, err)
	}

	debitShards, debitCents, ok := planDebits(balances, amount, shards, start)
	if !ok {
		return false, nil
	}
	tag, err := tx.Exec(ctx, `
UPDATE reserve_shards r
   SET balance_cents = r.balance_cents - d.debit, updated_at = clock_timestamp()
  FROM unnest($2::int[], $3::bigint[]) AS d(shard, debit)
 WHERE r.ispb = $1 AND r.shard = d.shard`, ispb, debitShards, debitCents)
	if err != nil {
		return false, fmt.Errorf("debit reserve shards of %s for %s: %w", ispb, endToEndID, err)
	}
	if int(tag.RowsAffected()) != len(debitShards) {
		return false, fmt.Errorf("debit reserve shards of %s for %s: updated %d of %d shards", ispb, endToEndID, tag.RowsAffected(), len(debitShards))
	}
	if err := addLedger(ctx, tx, endToEndID, ispb, -amount, ledgerHold); err != nil {
		return false, err
	}
	return true, nil
}

// shardBalance é o saldo de um shard lido sob lock.
type shardBalance struct {
	shard int32
	cents int64
}

// planDebits decide quanto tirar de cada shard para juntar amount, percorrendo
// os shards em sequência circular a partir de start e levando de cada um o que
// ele tem (no máximo o que falta). Devolve os shards e os débitos, em
// vetores paralelos prontos para o unnest, e ok=false se a soma não chega a
// amount. Só devolve shards com débito > 0.
//
// É uma função pura (sem banco) para ser testada à parte.
func planDebits(balances []shardBalance, amount int64, shards, start int) (debitShards []int32, debitCents []int64, ok bool) {
	byShard := make(map[int]int64, len(balances))
	for _, b := range balances {
		byShard[int(b.shard)] = b.cents
	}
	remaining := amount
	for i := 0; i < shards && remaining > 0; i++ {
		shard := (start + i) % shards
		take := min(byShard[shard], remaining)
		if take <= 0 {
			continue
		}
		debitShards = append(debitShards, int32(shard)) //nolint:gosec // shard < ReserveShards (16)
		debitCents = append(debitCents, take)
		remaining -= take
	}
	return debitShards, debitCents, remaining == 0
}

// shardKey identifica uma linha de reserve_shards.
type shardKey struct {
	ispb  string
	shard int
}

// reserveDeltas acumula créditos a aplicar nas reservas ao fim da transação,
// agregados por (ispb, shard). Aplicá-los todos no fim, em ordem crescente de
// (ispb, shard), tem dois efeitos: o lock de cada shard dura o mínimo possível
// (só até o COMMIT) e duas varreduras concorrentes nunca travam shards em
// ordens opostas (deadlock). Ver "Ordem de locks" acima.
type reserveDeltas struct {
	shards int
	cents  map[shardKey]int64
}

func newReserveDeltas(shards int) *reserveDeltas {
	return &reserveDeltas{shards: shards, cents: make(map[shardKey]int64)}
}

// add agenda um crédito de cents na reserva de ispb, no shard do EndToEndID
// (o mesmo shard que o HOLD dessa transferência debitou, então um RELEASE
// devolve o dinheiro exatamente de onde saiu).
func (d *reserveDeltas) add(ispb, endToEndID string, cents int64) {
	d.cents[shardKey{ispb, shardOf(endToEndID, d.shards)}] += cents
}

// upsertShardSQL soma um crédito a um shard. É um upsert: um participante
// conhecido sem reserva (fora do SPI_INITIAL_RESERVES), ou um shard ainda
// inexistente, ganha a linha ao receber seu primeiro crédito, em vez de o
// dinheiro sumir.
const upsertShardSQL = `
INSERT INTO reserve_shards (ispb, shard, balance_cents) VALUES ($1, $2, $3)
ON CONFLICT (ispb, shard) DO UPDATE
   SET balance_cents = reserve_shards.balance_cents + EXCLUDED.balance_cents,
       updated_at = clock_timestamp()`

// apply soma os créditos aos shards, em ordem crescente de (ispb, shard). Com
// mais de um shard, os comandos vão num pipeline (pgx.Batch): uma ida e volta
// ao banco, mas executados no servidor na ordem enfileirada, que é a ordem de
// locks.
func (d *reserveDeltas) apply(ctx context.Context, tx pgx.Tx) error {
	keys := slices.SortedFunc(maps.Keys(d.cents), func(a, b shardKey) int {
		return cmp.Or(cmp.Compare(a.ispb, b.ispb), cmp.Compare(a.shard, b.shard))
	})
	switch len(keys) {
	case 0:
		return nil
	case 1:
		k := keys[0]
		if _, err := tx.Exec(ctx, upsertShardSQL, k.ispb, k.shard, d.cents[k]); err != nil {
			return fmt.Errorf("credit reserve of %s (shard %d): %w", k.ispb, k.shard, err)
		}
		return nil
	}
	var batch pgx.Batch
	for _, k := range keys {
		batch.Queue(upsertShardSQL, k.ispb, k.shard, d.cents[k])
	}
	results := tx.SendBatch(ctx, &batch)
	for _, k := range keys {
		if _, err := results.Exec(); err != nil {
			_ = results.Close()
			return fmt.Errorf("credit reserve of %s (shard %d): %w", k.ispb, k.shard, err)
		}
	}
	return results.Close()
}

// reserveBalancesSQL lê a reserva de cada participante: a SOMA dos seus
// shards. Num único comando, então enxerga um instante só do banco (e dentro
// da transação REPEATABLE READ do snapshot, o mesmo instante das demais consultas).
const reserveBalancesSQL = `SELECT ispb, sum(balance_cents)::bigint FROM reserve_shards GROUP BY ispb`

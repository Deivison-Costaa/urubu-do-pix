-- Particiona (shard) as contas de reserva: "hot-account sharding".
--
-- O problema: na 0001 cada participante tinha UMA linha em reserve_accounts, e
-- todo HOLD, SETTLE e RELEASE fazia UPDATE nela e segurava o lock da linha até
-- o COMMIT (inclusive o fsync do WAL). Resultado: uma transação por vez por
-- participante, ~170 tx/s por linha, por mais conexões que houvesse. Uma linha
-- quente é uma fila de um só atendente.
--
-- A solução: dividir o saldo de cada participante em ReserveShards (16) linhas
-- independentes. O dinheiro é fungível, então qual linha guarda cada centavo
-- não importa; importa que 16 transações de ordens diferentes quase nunca
-- disputem a mesma linha. O saldo do participante passa a ser a SOMA dos seus
-- shards. O invariante central não muda, só a forma de calculá-lo:
--
--     Σ reserve_shards.balance_cents
--   + Σ transfers.amount_cents WHERE status = 'AWAITING_ACCEPT'
--   = spi_meta.initial_total_cents
--
-- O número de shards é FIXO (16, igual à constante ReserveShards em Go) e não
-- pode mudar sem uma nova migração que redistribua os saldos: o CHECK abaixo
-- faz um valor fora da faixa falhar na hora, em vez de criar um shard que
-- ninguém consulta.

-- Impede, durante a migração, que uma instância antiga (ainda na versão 0001)
-- debite a tabela que estamos copiando. Depois do COMMIT, o UPDATE dela
-- falha (reserve_accounts passa a ser uma view): melhor falhar alto do que
-- divergir em silêncio.
LOCK TABLE reserve_accounts IN ACCESS EXCLUSIVE MODE;

CREATE TABLE reserve_shards (
    ispb          char(8)     NOT NULL,
    shard         int         NOT NULL CHECK (shard >= 0 AND shard < 16),
    balance_cents bigint      NOT NULL CHECK (balance_cents >= 0),
    updated_at    timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (ispb, shard)
);

-- Distribui o saldo existente igualmente pelos 16 shards; o resto da divisão
-- inteira (0 a 15 centavos) fica no shard 0, então Σ shards = saldo original,
-- exatamente, centavo por centavo.
INSERT INTO reserve_shards (ispb, shard, balance_cents, updated_at)
SELECT r.ispb,
       s.shard,
       r.balance_cents / 16 + CASE WHEN s.shard = 0 THEN r.balance_cents % 16 ELSE 0 END,
       r.updated_at
  FROM reserve_accounts r
 CROSS JOIN generate_series(0, 15) AS s(shard);

-- A tabela antiga deixa de existir (ninguém mais escreve nela). No lugar fica
-- uma view somente leitura com o mesmo nome e as mesmas colunas, para quem
-- consulta o banco à mão ("quanto tem a reserva de cada banco?") e para o
-- contrato de dados continuar legível. O código do SPI lê reserve_shards.
DROP TABLE reserve_accounts;

CREATE VIEW reserve_accounts AS
SELECT ispb,
       sum(balance_cents)::bigint AS balance_cents,
       max(updated_at)            AS updated_at
  FROM reserve_shards
 GROUP BY ispb;

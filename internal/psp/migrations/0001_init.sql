-- Esquema do PSP (um banco por PSP: padrão single-tenant por banco).
-- As tabelas outbox e inbox NÃO ficam aqui: pkg/outbox.EnsureSchema as cria
-- logo depois das migrações.
--
-- Regra de ouro do dinheiro: o saldo só muda junto com um lançamento em
-- ledger_entries, na mesma transação. O auditor confere que a soma dos
-- lançamentos é igual à soma dos saldos.

CREATE TABLE accounts (
    account_id    text        PRIMARY KEY,
    owner_id      text        NOT NULL UNIQUE,
    owner_name    text        NOT NULL,
    -- Última linha de defesa: mesmo que um bug deixe passar um débito sem
    -- checar o saldo, o banco recusa a transação em vez de criar dinheiro.
    balance_cents bigint      NOT NULL CHECK (balance_cents >= 0),
    created_at    timestamptz NOT NULL DEFAULT now(),
    updated_at    timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE pix_keys (
    key           text        PRIMARY KEY,
    key_type      text        NOT NULL,
    account_id    text        NOT NULL REFERENCES accounts (account_id),
    -- NULL enquanto a chave não foi registrada no DICT (o registrador tenta
    -- em segundo plano até conseguir).
    registered_at timestamptz,
    -- O DICT respondeu 409: a chave já pertence a outra conta. Não adianta
    -- tentar de novo, então o registrador deixa de insistir.
    dict_conflict boolean     NOT NULL DEFAULT false
);

CREATE INDEX pix_keys_account_idx ON pix_keys (account_id);
-- Fila do registrador: só as chaves que ainda faltam.
CREATE INDEX pix_keys_pending_idx ON pix_keys (key)
    WHERE registered_at IS NULL AND NOT dict_conflict;

-- Pagamentos de SAÍDA (este PSP é o pagador), inclusive transferências
-- internas e as recusadas antes do débito.
CREATE TABLE payments (
    end_to_end_id   text        PRIMARY KEY,
    idempotency_key text        NOT NULL,
    payer_account   text        NOT NULL REFERENCES accounts (account_id),
    payee_ispb      text,
    payee_account   text,
    payee_name      text,
    pix_key         text,
    amount_cents    bigint      NOT NULL CHECK (amount_cents > 0),
    description     text,
    status          text        NOT NULL
                    CHECK (status IN ('PENDING', 'COMPLETED', 'REFUNDED', 'REJECTED')),
    reason          text,
    internal        boolean     NOT NULL DEFAULT false,
    fraud_score     integer,
    fraud_fallback  boolean     NOT NULL DEFAULT false,
    created_at      timestamptz NOT NULL DEFAULT now(),
    updated_at      timestamptz NOT NULL DEFAULT now(),
    completed_at    timestamptz,
    -- Idempotência: a mesma Idempotency-Key do mesmo pagador gera UM pagamento,
    -- mesmo com requisições simultâneas. É o banco quem garante.
    UNIQUE (payer_account, idempotency_key)
);

CREATE INDEX payments_status_idx ON payments (status);

-- Pagamentos de ENTRADA (este PSP é o recebedor). Só o SettlementNotice
-- SETTLED credita a conta; o CreditRequest apenas registra o aceite.
CREATE TABLE inbound_payments (
    end_to_end_id    text        PRIMARY KEY,
    payer_ispb       text        NOT NULL DEFAULT '',
    payer_account    text        NOT NULL DEFAULT '',
    payer_name       text        NOT NULL DEFAULT '',
    -- Sem chave estrangeira de propósito: um CreditRequest para uma conta
    -- inexistente também precisa ficar registrado (REJECTED ACCOUNT_NOT_FOUND).
    payee_account    text        NOT NULL,
    amount_cents     bigint      NOT NULL CHECK (amount_cents > 0),
    status           text        NOT NULL
                     CHECK (status IN ('ACCEPTED', 'REJECTED', 'COMPLETED')),
    reason           text,
    order_created_at timestamptz,
    created_at       timestamptz NOT NULL DEFAULT now(),
    updated_at       timestamptz NOT NULL DEFAULT now(),
    credited_at      timestamptz
);

CREATE INDEX inbound_payments_status_idx ON inbound_payments (status);

-- Razão: todo movimento de saldo, inclusive o SEED.
CREATE TABLE ledger_entries (
    id            bigserial   PRIMARY KEY,
    account_id    text        NOT NULL REFERENCES accounts (account_id),
    end_to_end_id text,
    delta_cents   bigint      NOT NULL,
    kind          text        NOT NULL CHECK (kind IN ('SEED', 'DEBIT', 'CREDIT', 'REFUND')),
    created_at    timestamptz NOT NULL DEFAULT now()
);

-- Extrato: os lançamentos mais recentes de uma conta.
CREATE INDEX ledger_entries_account_idx ON ledger_entries (account_id, id DESC);

-- Defesa em profundidade contra dinheiro duplicado: um mesmo pagamento só pode
-- gerar um lançamento de cada tipo por conta (um DEBIT, um CREDIT, um REFUND).
-- A lógica de estados já impede o segundo; se um bug a furar, o banco recusa.
CREATE UNIQUE INDEX ledger_entries_movement_uniq
    ON ledger_entries (end_to_end_id, account_id, kind)
    WHERE end_to_end_id IS NOT NULL;

-- Esquema do SPI. As tabelas outbox e inbox vêm de pkg/outbox (EnsureSchema).
--
-- Invariante central (vale a todo instante, em toda transação confirmada):
--
--     Σ reserve_accounts.balance_cents
--   + Σ transfers.amount_cents WHERE status = 'AWAITING_ACCEPT'
--   = spi_meta.initial_total_cents
--
-- Dinheiro só muda de lugar dentro do SPI (reserva -> hold -> reserva); nunca
-- é criado nem destruído depois do bootstrap.

-- Uma conta de reserva por banco participante. O CHECK impede saldo negativo
-- mesmo que um bug tente debitar demais: a transação inteira falha.
CREATE TABLE reserve_accounts (
    ispb          char(8)     PRIMARY KEY,
    balance_cents bigint      NOT NULL CHECK (balance_cents >= 0),
    updated_at    timestamptz NOT NULL DEFAULT now()
);

-- Uma única linha (id = 1): o total criado no bootstrap, contra o qual o
-- auditor confere a conservação do dinheiro.
CREATE TABLE spi_meta (
    id                  int         PRIMARY KEY CHECK (id = 1),
    initial_total_cents bigint      NOT NULL,
    created_at          timestamptz NOT NULL DEFAULT now()
);

-- Uma linha por EndToEndID. A chave primária é a barreira de idempotência: a
-- ordem repetida cai no ON CONFLICT DO NOTHING e não move dinheiro de novo.
--
-- COLLATE "C": a ordenação é bytewise (a mesma de string em Go), o que mantém
-- a paginação por cursor de /audit/transfers igual em qualquer locale do banco.
--
-- Os ISPBs são text (e não char(8)) porque uma ordem inválida pode trazer um
-- ISPB qualquer, e ela também é registrada (REJECTED). Pelo mesmo motivo o
-- CHECK do valor só exige amount_cents > 0 para ordens que não foram rejeitadas.
CREATE TABLE transfers (
    end_to_end_id    text        COLLATE "C" PRIMARY KEY,
    payer_ispb       text        NOT NULL,
    payer_account    text        NOT NULL,
    payer_name       text        NOT NULL,
    payee_ispb       text        NOT NULL,
    payee_account    text        NOT NULL,
    amount_cents     bigint      NOT NULL,
    status           text        NOT NULL CHECK (status IN ('AWAITING_ACCEPT', 'SETTLED', 'REJECTED')),
    reason           text        NOT NULL DEFAULT '',
    order_created_at timestamptz NOT NULL,
    accept_deadline  timestamptz,
    created_at       timestamptz NOT NULL DEFAULT now(),
    updated_at       timestamptz NOT NULL DEFAULT now(),
    settled_at       timestamptz,
    CONSTRAINT transfers_amount_positive CHECK (amount_cents > 0 OR status = 'REJECTED'),
    -- Só uma transferência em AWAITING_ACCEPT tem dinheiro bloqueado, e ela
    -- sempre tem prazo; só uma SETTLED tem settled_at.
    CONSTRAINT transfers_awaiting_has_deadline CHECK (status <> 'AWAITING_ACCEPT' OR accept_deadline IS NOT NULL),
    CONSTRAINT transfers_settled_at CHECK ((status = 'SETTLED') = (settled_at IS NOT NULL))
);

-- A varredura de prazo só olha as transferências em espera, em ordem de prazo.
CREATE INDEX transfers_awaiting_deadline_idx
    ON transfers (accept_deadline) WHERE status = 'AWAITING_ACCEPT';

-- Razão do SPI: todo movimento de reserva fica registrado.
--   INITIAL  saldo inicial (sem EndToEndID)
--   HOLD     bloqueio na reserva do pagador (delta < 0)
--   RELEASE  devolução do bloqueio ao pagador (delta > 0)
--   SETTLE   crédito na reserva do recebedor (delta > 0)
-- Para cada ISPB, Σ delta_cents = saldo da reserva.
CREATE TABLE ledger_entries (
    id           bigserial   PRIMARY KEY,
    end_to_end_id text       COLLATE "C",
    ispb         char(8)     NOT NULL,
    delta_cents  bigint      NOT NULL,
    kind         text        NOT NULL CHECK (kind IN ('INITIAL', 'HOLD', 'RELEASE', 'SETTLE')),
    created_at   timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT ledger_delta_sign CHECK (
        (kind = 'HOLD' AND delta_cents < 0)
        OR (kind IN ('RELEASE', 'SETTLE') AND delta_cents > 0)
        OR (kind = 'INITIAL' AND delta_cents >= 0)
    )
);

-- UNIQUE de propósito: cada EndToEndID tem no máximo um HOLD, um RELEASE e um
-- SETTLE. É a rede de segurança por construção contra liquidação duplicada
-- (a guarda de estado sob lock de linha já a impede; este índice faria a
-- transação falhar em vez de gravar o segundo lançamento caso algum bug futuro
-- tentasse). Lançamentos INITIAL têm end_to_end_id nulo e não colidem.
CREATE UNIQUE INDEX ledger_entries_e2e_kind_idx ON ledger_entries (end_to_end_id, kind);

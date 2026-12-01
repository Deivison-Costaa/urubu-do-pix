-- Vínculos chave Pix -> conta. A chave é a chave primária: uma chave aponta
-- para no máximo uma conta.
CREATE TABLE pix_keys (
    key        text        PRIMARY KEY,
    key_type   text        NOT NULL CHECK (key_type IN ('EMAIL', 'PHONE', 'CPF', 'EVP')),
    ispb       char(8)     NOT NULL,
    account    text        NOT NULL,
    owner_id   text        NOT NULL,
    owner_name text        NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now()
);

-- Listar/remover as chaves de uma conta.
CREATE INDEX pix_keys_ispb_account_idx ON pix_keys (ispb, account);

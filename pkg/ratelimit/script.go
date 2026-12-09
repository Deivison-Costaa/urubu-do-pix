package ratelimit

// Script Lua do token bucket.
//
// Por que Lua? Um token bucket precisa ler o estado (fichas e instante da
// última atualização), calcular a reposição, decidir e gravar o novo estado.
// Se isso fosse feito no cliente com comandos separados (GET ... SET), duas
// instâncias do serviço poderiam ler o mesmo saldo ao mesmo tempo e ambas
// gastar as mesmas fichas (condição de corrida: o limite seria furado). O
// Redis executa um script Lua de forma atômica, sem intercalar outros
// comandos, então a leitura-cálculo-escrita vira uma operação indivisível, mesmo
// com várias instâncias do DICT consultando o mesmo balde.
//
// Por que o TIME do Redis? Se cada cliente usasse o próprio relógio, o
// desalinhamento entre as máquinas (clock skew) faria o balde repor fichas a
// mais ou a menos. Com um único relógio, o do Redis, todos concordam.
//
// Estado de cada balde: um hash com dois campos,
//
//	tokens  fichas disponíveis (pode ser fracionária e, após penalidades, negativa)
//	ts      instante da última atualização, em microssegundos do TIME do Redis
//
// Ausência da chave significa "balde cheio": é o que acontece na primeira
// consulta e depois que a chave expira. A expiração é programada para
// o momento em que o balde estaria cheio de novo (mais uma margem), então
// apagar a chave nesse ponto não muda o resultado de nenhuma consulta futura e
// o Redis não acumula baldes de pagadores que sumiram.
//
// Valores numéricos fracionários voltam do script como strings: o Redis
// converte números Lua em inteiros ao responder, o que truncaria as fichas.
const bucketScript = `
-- KEYS[1]  chave do balde
-- ARGV[1]  custo da operação, em fichas
-- ARGV[2]  capacidade do balde (burst), em fichas
-- ARGV[3]  taxa de reposição, em fichas por segundo
-- ARGV[4]  modo: "take" (debita só se houver fichas) ou "penalize" (debita sempre)
--
-- Retorno: { permitido (1 ou 0), fichas restantes (string), espera em µs (string) }

local key   = KEYS[1]
local cost  = tonumber(ARGV[1])
local burst = tonumber(ARGV[2])
local rate  = tonumber(ARGV[3])
local mode  = ARGV[4]

-- Tolerância para erros de arredondamento de ponto flutuante: sem ela, esperar
-- exatamente o RetryAfter calculado poderia ainda faltar 1e-15 ficha.
local EPSILON = 1e-9
-- Teto da expiração (10 anos, em ms), para nunca estourar o inteiro do Redis
-- com taxas absurdamente pequenas.
local MAX_TTL_MS = 315360000000

-- Relógio do Redis, em microssegundos.
local t = redis.call('TIME')
local now_us = tonumber(t[1]) * 1000000 + tonumber(t[2])

-- Estado atual (ou balde cheio, se não existe).
local state  = redis.call('HMGET', key, 'tokens', 'ts')
local tokens = tonumber(state[1])
local ts     = tonumber(state[2])
if tokens == nil or ts == nil then
  tokens = burst
  ts = now_us
end

-- Reposição proporcional ao tempo decorrido, limitada à capacidade.
local elapsed_us = math.max(0, now_us - ts)
tokens = math.min(burst, tokens + (elapsed_us / 1000000) * rate)

local allowed = 1
local retry_us = 0

if mode == 'penalize' then
  -- Penalidade: debita sem verificar. O saldo pode ficar negativo, mas não
  -- abaixo de -burst, para que uma rajada de penalidades não gere uma "dívida"
  -- impagável: no pior caso o pagador espera 2*burst/rate.
  tokens = math.max(-burst, tokens - cost)
else
  if cost <= burst and tokens >= cost - EPSILON then
    tokens = math.max(0, tokens - cost)
  else
    allowed = 0
    -- Tempo até ter "cost" fichas. Se cost > burst isso nunca acontece de
    -- fato (o balde nunca passa de burst), mas o valor é calculado mesmo assim.
    retry_us = math.ceil(((cost - tokens) / rate) * 1000000)
  end
end

-- Só grava quando o estado mudou. Uma consulta negada não altera o balde, e
-- não criar a chave nesse caso evita lixo para custos impossíveis.
if allowed == 1 then
  redis.call('HSET', key,
    'tokens', string.format('%.17g', tokens),
    'ts',     string.format('%.0f', now_us))
  -- Expira quando o balde estiver cheio de novo, mais 1s de margem.
  local ttl_ms = math.ceil(((burst - tokens) / rate) * 1000) + 1000
  redis.call('PEXPIRE', key, string.format('%.0f', math.min(ttl_ms, MAX_TTL_MS)))
end

return {
  allowed,
  string.format('%.17g', math.max(0, tokens)),
  string.format('%.0f', retry_us),
}
`

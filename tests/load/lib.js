// Módulo comum dos scripts de carga do Urubu do Pix (pix.js e smoke.js).
//
// Fluxo: setup() obtém um token por usuário (150 com o padrão). Cada iteração sorteia
// pagador e recebedor, faz POST /v1/payments e, numa amostra das iterações, faz polling
// de GET /v1/payments/{e2e} até o estado final. Ao fim, handleSummary imprime o resumo
// e consulta o p99 fim a fim no Prometheus.

import http from 'k6/http';
import { Counter, Rate, Trend } from 'k6/metrics';
import { sleep } from 'k6';

// 422 é rejeição de negócio (saldo, antifraude, chave inexistente): resposta válida,
// não erro HTTP. Sem isto, http_req_failed contaria essas respostas como falha.
http.setResponseCallback(http.expectedStatuses({ min: 200, max: 299 }, 422));

// ---------------------------------------------------------------- Métricas

// Resultado de cada POST /v1/payments.
export const paymentsAccepted = new Counter('payments_accepted'); // 202 (novo)
export const paymentsRejectedBusiness = new Counter('payments_rejected_business'); // 422
export const paymentsError = new Counter('payments_error'); // 429, 5xx, falha de rede etc.
export const paymentsOkRate = new Rate('payments_ok_rate'); // aceito ou rejeitado pelo negócio

// Medição do lado do cliente, em ms: do envio do POST até a primeira leitura com estado final.
export const e2eObserved = new Trend('pix_e2e_observed', true);
// Tamanho da amostra da Trend (o resumo do k6 não publica count para Trend).
export const e2eObservedSamples = new Counter('pix_e2e_observed_samples');
// Amostras que não chegaram a estado final dentro de POLL_TIMEOUT_MS.
export const e2eObservedTimeout = new Counter('pix_e2e_observed_timeout');

// Limites do teste. Os valores são os critérios de aceitação da chamada (não o C3 em si,
// que é avaliado no resumo com o p99 do servidor).
export const THRESHOLDS = {
  http_req_failed: ['rate<0.01'],
  'http_req_duration{name:create_payment}': ['p(99)<500'],
  payments_ok_rate: ['rate>0.99'],
};

// ---------------------------------------------------------------- Constantes

const PSPS = ['a', 'b', 'c'];
// Senha de todos os usuários de teste (ver deploy/keycloak/realm-urubu.json).
const PASSWORD = 'urubu123';
const POLL_INTERVAL_S = 0.2;
const POLL_TIMEOUT_MS = 10000;
const MAX_ERROR_LOGS_PER_VU = 3;
// R$ 666,66, o "valor do urubu": o antifraude sempre rejeita. Fora da faixa de sorteio
// (R$ 1,00 a R$ 50,00), mas o laço abaixo protege caso a faixa mude.
const UNREACHABLE_AMOUNT = 66666;

// Contador de erros logados por VU (cada VU tem o próprio módulo, logo o próprio contador).
let errorLogs = 0;

// ---------------------------------------------------------------- Configuração

function envString(name, fallback) {
  const value = __ENV[name];
  return value === undefined || value === '' ? fallback : String(value);
}

function envInt(name, fallback) {
  const raw = envString(name, String(fallback));
  const n = Number(raw);
  if (!Number.isInteger(n) || n <= 0) {
    throw new Error(`variável ${name} inválida: "${raw}" (esperado inteiro positivo)`);
  }
  return n;
}

function stripTrailingSlash(url) {
  return url.replace(/\/+$/, '');
}

// Lê as variáveis de ambiente; "defaults" traz os padrões próprios de cada script.
export function readConfig(defaults) {
  const cfg = {
    gatewayUrl: stripTrailingSlash(envString('GATEWAY_URL', 'http://gateway:8080')),
    keycloakUrl: stripTrailingSlash(envString('KEYCLOAK_URL', 'http://keycloak:8080')),
    prometheusUrl: stripTrailingSlash(envString('PROMETHEUS_URL', 'http://prometheus:9090')),
    rate: envInt('RATE', defaults.rate),
    duration: envString('DURATION', defaults.duration),
    usersPerPsp: envInt('USERS_PER_PSP', defaults.usersPerPsp),
    preAllocatedVUs: envInt('PRE_ALLOCATED_VUS', defaults.preAllocatedVUs),
    maxVUs: envInt('MAX_VUS', defaults.maxVUs),
    observeFraction: defaults.observeFraction,
  };
  // O seed padrão cria 50 contas por PSP; o perfil "scale" do k8s-stack cria 500 (SEED_ACCOUNTS)
  // e o realm do Keycloak precisa ter o mesmo número de usuários (cmd/realmgen -users).
  if (cfg.usersPerPsp > 999) {
    throw new Error('USERS_PER_PSP deve ser de 1 a 999 (e não maior que SEED_ACCOUNTS dos PSPs, padrão 50)');
  }
  return cfg;
}

// ---------------------------------------------------------------- Usuários e tokens

// Lista os usuários de teste: cliente-<slug>-001 ... cliente-<slug>-<n>, para a, b e c.
export function listUsers(usersPerPsp) {
  const users = [];
  for (const slug of PSPS) {
    for (let i = 1; i <= usersPerPsp; i++) {
      users.push({ slug, ownerId: `cliente-${slug}-${String(i).padStart(3, '0')}` });
    }
  }
  return users;
}

// Obtém um token por usuário (em lote) e devolve { ownerId: token }.
// Usuários que falham são tentados de novo (até 3 rodadas, 1 s entre elas), para que um
// soluço transitório não aborte o teste. Se algum continuar sem token, o setup para com
// a lista dos primeiros erros.
const SETUP_ATTEMPTS = 3;

export function obtainTokens(cfg, users) {
  const url = `${cfg.keycloakUrl}/realms/urubu/protocol/openid-connect/token`;
  const tokens = {};
  let pending = users;
  let failures = [];

  for (let attempt = 1; attempt <= SETUP_ATTEMPTS && pending.length > 0; attempt++) {
    if (attempt > 1) sleep(1);
    const responses = http.batch(
      pending.map((u) => ({
        method: 'POST',
        url,
        body: { grant_type: 'password', client_id: 'urubu-app', username: u.ownerId, password: PASSWORD },
        params: { tags: { name: 'keycloak_token' } },
      })),
    );

    const retry = [];
    failures = [];
    responses.forEach((res, i) => {
      const ownerId = pending[i].ownerId;
      let token;
      if (res.status === 200) {
        try {
          token = res.json('access_token');
        } catch (e) {
          token = undefined;
        }
      }
      if (token) {
        tokens[ownerId] = token;
      } else {
        retry.push(pending[i]);
        failures.push(`${ownerId} (status ${res.status}${res.error ? ', ' + res.error : ''})`);
      }
    });
    pending = retry;
  }

  if (pending.length > 0) {
    throw new Error(
      `setup: falha ao obter token de ${pending.length} de ${users.length} usuários em ${url} ` +
        `após ${SETUP_ATTEMPTS} tentativas. Primeiros: ${failures.slice(0, 3).join('; ')}. ` +
        'Confira KEYCLOAK_URL e se o Keycloak está no ar.',
    );
  }
  return tokens;
}

// ---------------------------------------------------------------- Iteração

function randInt(min, max) {
  return min + Math.floor(Math.random() * (max - min + 1));
}

// Sorteia pagador, recebedor e valor.
// Recebedor de outro PSP em 85% dos casos; do mesmo PSP (transferência interna) em 15%.
// Valor entre R$ 1,00 e R$ 50,00 (100 a 5000 centavos).
function pickPayment(users, byPsp) {
  const payer = users[randInt(0, users.length - 1)];

  let payee;
  if (Math.random() < 0.85) {
    const others = PSPS.filter((s) => s !== payer.slug);
    const slug = others[randInt(0, others.length - 1)];
    payee = byPsp[slug][randInt(0, byPsp[slug].length - 1)];
  } else {
    const same = byPsp[payer.slug].filter((u) => u !== payer);
    payee = same[randInt(0, same.length - 1)];
  }

  let amount;
  do {
    amount = randInt(100, 5000);
  } while (amount === UNREACHABLE_AMOUNT);

  return { payer, payee, amount };
}

// Polling de GET /v1/payments/{e2e} até o estado final (qualquer coisa além de PENDING).
// Mede desde o início do POST; o intervalo de polling limita a resolução a ~200 ms.
function waitFinalState(cfg, token, slug, e2e, start) {
  const url = `${cfg.gatewayUrl}/psp-${slug}/v1/payments/${e2e}`;
  while (Date.now() - start < POLL_TIMEOUT_MS) {
    const res = http.get(url, {
      headers: { Authorization: `Bearer ${token}` },
      tags: { name: 'get_payment' },
    });
    if (res.status === 200) {
      let status;
      try {
        status = res.json('status');
      } catch (e) {
        status = undefined;
      }
      if (status && status !== 'PENDING') {
        e2eObserved.add(Date.now() - start);
        e2eObservedSamples.add(1);
        return;
      }
    }
    sleep(POLL_INTERVAL_S);
  }
  e2eObservedTimeout.add(1);
}

// Uma iteração: um POST /v1/payments e, numa amostra, o polling até o estado final.
export function runIteration(cfg, tokens, users, byPsp) {
  const { payer, payee, amount } = pickPayment(users, byPsp);
  const token = tokens[payer.ownerId];
  const start = Date.now();

  const res = http.post(
    `${cfg.gatewayUrl}/psp-${payer.slug}/v1/payments`,
    JSON.stringify({ pix_key: `${payee.ownerId}@urubu.pix`, amount_cents: amount, description: 'k6' }),
    {
      headers: {
        'Content-Type': 'application/json',
        Authorization: `Bearer ${token}`,
        'Idempotency-Key': crypto.randomUUID(),
      },
      tags: { name: 'create_payment' },
    },
  );

  if (res.status === 202 || res.status === 200) {
    paymentsAccepted.add(1);
    paymentsOkRate.add(true);
    if (Math.random() < cfg.observeFraction) {
      let e2e;
      try {
        e2e = res.json('end_to_end_id');
      } catch (e) {
        e2e = undefined;
      }
      if (e2e) {
        waitFinalState(cfg, token, payer.slug, e2e, start);
      }
    }
  } else if (res.status === 422) {
    paymentsRejectedBusiness.add(1);
    paymentsOkRate.add(true);
  } else {
    paymentsError.add(1);
    paymentsOkRate.add(false);
    if (errorLogs < MAX_ERROR_LOGS_PER_VU) {
      errorLogs++;
      const detalhe = res.error ? ` (${res.error})` : '';
      console.warn(`create_payment: status ${res.status}${detalhe}: ${String(res.body).slice(0, 200)}`);
    }
  }
}

// ---------------------------------------------------------------- Cenário

// Consulta o p99 fim a fim no Prometheus, sobre a janela do teste inteiro.
// Nunca lança exceção: devolve { value } ou { error }.
function queryServerP99(cfg) {
  const promql = `histogram_quantile(0.99, sum by (le) (rate(pix_e2e_latency_seconds_bucket[${cfg.duration}])))`;
  const url = `${cfg.prometheusUrl}/api/v1/query?query=${encodeURIComponent(promql)}`;
  try {
    const res = http.get(url, { timeout: '10s', tags: { name: 'prometheus_query' } });
    if (res.status !== 200) {
      return { error: res.error || `HTTP ${res.status}` };
    }
    const body = res.json();
    if (body.status !== 'success') {
      return { error: body.error || 'resposta sem status success' };
    }
    const result = body.data.result;
    if (!result || result.length === 0) {
      return { error: 'série vazia (nenhuma amostra de pix_e2e_latency_seconds na janela)' };
    }
    const value = parseFloat(result[0].value[1]);
    if (Number.isNaN(value)) {
      return { error: `valor inválido: ${result[0].value[1]}` };
    }
    return { value };
  } catch (e) {
    return { error: String(e) };
  }
}

// Monta o texto do resumo (stdout) e o JSON completo. checkC3 liga o veredito do C3.
export function buildSummary(data, cfg, { title, jsonPath, checkC3 }) {
  const metric = (name, field) => {
    const m = data.metrics[name];
    return m && m.values ? m.values[field] : undefined;
  };
  const count = (name) => metric(name, 'count') || 0;
  const ms = (x) => (x === undefined ? 'n/d' : `${x.toFixed(1)} ms`);
  const pct = (x) => (x === undefined ? 'n/d' : `${(x * 100).toFixed(2)}%`);

  // Nenhuma iteração rodou (em geral, setup falhou). Não há o que avaliar, e não se consulta
  // o Prometheus, para não mostrar um p99 de outra execução como se fosse esta.
  const iterations = count('iterations');
  if (iterations === 0) {
    return {
      stdout: `\n========== Urubu do Pix: ${title} ==========\nTESTE NÃO EXECUTADO: nenhuma iteração rodou. Veja o erro acima (em geral do setup).\n`,
      [jsonPath]: JSON.stringify({ ...data, resumo: { titulo: title, config: cfg, executado: false } }, null, 2),
    };
  }

  const serverP99 = queryServerP99(cfg);

  // Iterações descartadas = o k6 não tinha VU livre para manter a taxa alvo.
  const dropped = count('dropped_iterations');
  const droppedFraction = iterations + dropped > 0 ? dropped / (iterations + dropped) : 1;

  const failedThresholds = [];
  for (const [name, m] of Object.entries(data.metrics)) {
    if (!m.thresholds) continue;
    for (const [expr, t] of Object.entries(m.thresholds)) {
      if (!t.ok) failedThresholds.push(`${name} [${expr}]`);
    }
  }

  // C3: p99 do servidor <= 2 s E taxa sustentada (menos de 1% de iterações descartadas).
  const serverOk = serverP99.value !== undefined && serverP99.value <= 2;
  const rateOk = droppedFraction < 0.01;
  const c3Pass = serverOk && rateOk;

  const lines = [
    '',
    `========== Urubu do Pix: ${title} ==========`,
    `Alvo: ${cfg.rate} pagamentos/s por ${cfg.duration} | gateway ${cfg.gatewayUrl}`,
    `Iterações concluídas: ${iterations} | descartadas: ${dropped} (${pct(droppedFraction)})`,
    '',
    'Pagamentos (POST /v1/payments):',
    `  aceitos (202)              : ${count('payments_accepted')}`,
    `  rejeitados pelo negócio    : ${count('payments_rejected_business')} (422, resposta válida)`,
    `  erros                      : ${count('payments_error')}`,
    `  payments_ok_rate           : ${pct(metric('payments_ok_rate', 'rate'))} (limite > 99%)`,
    `  http_req_failed            : ${pct(metric('http_req_failed', 'rate'))} (limite < 1%)`,
    `  create_payment p(99)       : ${ms(metric('http_req_duration{name:create_payment}', 'p(99)'))} (limite < 500 ms)`,
    `  create_payment med / p(95) : ${ms(metric('http_req_duration{name:create_payment}', 'med'))} / ${ms(metric('http_req_duration{name:create_payment}', 'p(95)'))}`,
    '',
    `Observado pelo cliente (amostra de ${pct(cfg.observeFraction)} das iterações, pix_e2e_observed):`,
    `  com estado final: ${count('pix_e2e_observed_samples')} | sem estado final em 10 s: ${count('pix_e2e_observed_timeout')}`,
    `  med / p(90) / p(99)        : ${ms(metric('pix_e2e_observed', 'med'))} / ${ms(metric('pix_e2e_observed', 'p(90)'))} / ${ms(metric('pix_e2e_observed', 'p(99)'))}`,
    '',
    `Fim a fim no servidor (Prometheus, pix_e2e_latency_seconds, janela ${cfg.duration}):`,
    serverP99.error
      ? `  AVISO: não foi possível consultar o Prometheus em ${cfg.prometheusUrl}: ${serverP99.error}`
      : `  p99: ${serverP99.value.toFixed(3)} s`,
    '',
    `Thresholds: ${failedThresholds.length === 0 ? 'todos OK' : 'FALHARAM: ' + failedThresholds.join(', ')}`,
    '',
  ];

  if (checkC3) {
    if (serverP99.value === undefined) {
      lines.push(`C3 (p99 fim a fim <= 2 s a ${cfg.rate}/s): NÃO AVALIADO (sem p99 do servidor)`);
    } else {
      lines.push(`C3 (p99 fim a fim <= 2 s a ${cfg.rate}/s): ${c3Pass ? 'PASSOU' : 'NÃO PASSOU'}`);
      lines.push(`  p99 do servidor ${serverP99.value.toFixed(3)} s (<= 2 s): ${serverOk ? 'ok' : 'acima'}`);
      lines.push(`  taxa sustentada ${pct(1 - droppedFraction)} (>= 99%): ${rateOk ? 'ok' : 'abaixo'}`);
    }
  } else {
    lines.push(`C3: não se aplica a este smoke (${cfg.rate}/s por ${cfg.duration}). O p99 acima é só informativo.`);
  }

  const json = JSON.stringify(
    {
      ...data,
      resumo: {
        titulo: title,
        config: cfg,
        executado: true,
        p99_servidor_s: serverP99.value,
        prometheus_erro: serverP99.error,
        fracao_descartadas: droppedFraction,
        c3_passou: checkC3 && serverP99.value !== undefined ? c3Pass : null,
        thresholds_falhas: failedThresholds,
      },
    },
    null,
    2,
  );

  return { stdout: lines.join('\n') + '\n', [jsonPath]: json };
}

// Ponto de entrada dos scripts: junta configuração, opções, setup, iteração e resumo.
// defaults: rate, duration, usersPerPsp, preAllocatedVUs, maxVUs, observeFraction.
export function createScenario(defaults) {
  const cfg = readConfig(defaults);
  const users = listUsers(cfg.usersPerPsp);
  const byPsp = {};
  for (const slug of PSPS) {
    byPsp[slug] = users.filter((u) => u.slug === slug);
  }

  return {
    cfg,
    options: {
      scenarios: {
        payments: {
          executor: 'constant-arrival-rate',
          rate: cfg.rate,
          timeUnit: '1s',
          duration: cfg.duration,
          preAllocatedVUs: cfg.preAllocatedVUs,
          maxVUs: cfg.maxVUs,
        },
      },
      thresholds: THRESHOLDS,
      summaryTrendStats: ['avg', 'min', 'med', 'max', 'p(90)', 'p(95)', 'p(99)'],
    },
    setup: () => obtainTokens(cfg, users),
    iterate: (tokens) => runIteration(cfg, tokens, users, byPsp),
    handleSummary: (data, opts) => buildSummary(data, cfg, opts),
  };
}

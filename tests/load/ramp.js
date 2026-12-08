// Rampa em degraus para medir o autoscaling horizontal e o teto do sistema.
//
// Cenário ramping-arrival-rate: sobe a taxa em degraus (100 -> 500 -> 1.000 -> ... -> 3.000
// pagamentos/s, 2 min cada, com 10 s de transição), desce até 100/s em 3 min e fica 3 min em
// 100/s para observar a redução de réplicas. Reaproveita lib.js (mesmo fluxo de pix.js).
//
// Cada VU recebe a tag `step` (s1..s7, down, tail) conforme o tempo desde o início do cenário,
// e o handleSummary imprime uma tabela por degrau (aceitos, erros, p99 da criação, p99 observado
// pelo cliente). Variáveis (além das de lib.js): STEPS ("100,500,..."), STEP_DURATION ("2m"),
// DOWN_DURATION ("3m"), TAIL_DURATION ("3m"), SETUP_TIMEOUT ("10m").
//
// Rodar no cluster: bash deploy/k8s-stack/ramp.sh <rotulo>.

import exec from 'k6/execution';
import { createScenario } from './lib.js';

function durSeconds(text) {
  const m = /^(\d+)(s|m)$/.exec(text);
  if (!m) throw new Error(`duração inválida: "${text}" (use 90s ou 2m)`);
  return Number(m[1]) * (m[2] === 'm' ? 60 : 1);
}
const env = (name, fallback) => (__ENV[name] === undefined || __ENV[name] === '' ? fallback : __ENV[name]);

const STEPS = env('STEPS', '100,500,1000,1500,2000,2500,3000').split(',').map(Number);
const STEP_S = durSeconds(env('STEP_DURATION', '2m'));
const DOWN_S = durSeconds(env('DOWN_DURATION', '3m'));
const TAIL_S = durSeconds(env('TAIL_DURATION', '3m'));
const TRANSITION_S = 10;
const FLOOR = STEPS[0];

// Estágios do k6 e fronteiras (em segundos) de cada degrau, para a tag `step`.
const stages = [];
const bounds = []; // { name, from, to, rate }
let t = 0;
STEPS.forEach((rate, i) => {
  stages.push({ target: rate, duration: `${TRANSITION_S}s` });
  stages.push({ target: rate, duration: `${STEP_S - TRANSITION_S}s` });
  bounds.push({ name: `s${i + 1}`, from: t, to: t + STEP_S, rate });
  t += STEP_S;
});
stages.push({ target: FLOOR, duration: `${DOWN_S}s` });
bounds.push({ name: 'down', from: t, to: t + DOWN_S, rate: `${STEPS[STEPS.length - 1]}->${FLOOR}` });
t += DOWN_S;
stages.push({ target: FLOOR, duration: `${TAIL_S}s` });
bounds.push({ name: 'tail', from: t, to: t + TAIL_S, rate: FLOOR });
t += TAIL_S;
const TOTAL_S = t;

const peak = Math.max(...STEPS);
const teste = createScenario({
  rate: peak,
  duration: `${TOTAL_S}s`,
  usersPerPsp: 500,
  preAllocatedVUs: 200,
  maxVUs: 1000,
  observeFraction: 0.01,
});

const subs = [];
for (const b of bounds) {
  subs.push(
    [`http_req_duration{name:create_payment,step:${b.name}}`, ['p(99)<1000000']],
    [`payments_accepted{step:${b.name}}`, ['count>=0']],
    [`payments_rejected_business{step:${b.name}}`, ['count>=0']],
    [`payments_error{step:${b.name}}`, ['count>=0']],
    [`pix_e2e_observed{step:${b.name}}`, ['p(99)<1000000']],
    [`pix_e2e_observed_timeout{step:${b.name}}`, ['count>=0']],
  );
}

export const options = {
  ...teste.options,
  setupTimeout: env('SETUP_TIMEOUT', '10m'),
  scenarios: {
    payments: {
      executor: 'ramping-arrival-rate',
      startRate: FLOOR,
      timeUnit: '1s',
      stages,
      preAllocatedVUs: teste.cfg.preAllocatedVUs,
      maxVUs: teste.cfg.maxVUs,
    },
  },
  // Sub-métricas por degrau só existem no resumo se algum threshold as cita.
  thresholds: { ...teste.options.thresholds, ...Object.fromEntries(subs) },
};

export function setup() {
  return teste.setup();
}

export default function (tokens) {
  const elapsed = (Date.now() - exec.scenario.startTime) / 1000;
  const b = bounds.find((x) => elapsed >= x.from && elapsed < x.to) || bounds[bounds.length - 1];
  exec.vu.tags.step = b.name;
  teste.iterate(tokens);
}

export function handleSummary(data) {
  const base = teste.handleSummary(data, {
    title: 'rampa em degraus (autoscaling)',
    jsonPath: '/scripts/results/ramp-summary.json',
    checkC3: false,
  });

  const val = (name, field) => {
    const m = data.metrics[name];
    return m && m.values ? m.values[field] : undefined;
  };
  const ms = (x) => (x === undefined ? 'n/d' : x.toFixed(0));
  const rows = [
    'degrau  alvo/s      aceitos  rejeit.  erros   taxa obtida/s  create p99(ms)  e2e cliente p99(ms)  e2e sem final',
  ];
  const csv = ['step,target_rate,duration_s,accepted,rejected,errors,achieved_rate,create_p99_ms,e2e_obs_p99_ms,e2e_obs_timeouts'];
  for (const b of bounds) {
    const dur = b.to - b.from;
    const acc = val(`payments_accepted{step:${b.name}}`, 'count') || 0;
    const rej = val(`payments_rejected_business{step:${b.name}}`, 'count') || 0;
    const err = val(`payments_error{step:${b.name}}`, 'count') || 0;
    const rate = (acc + rej + err) / dur;
    const cp99 = val(`http_req_duration{name:create_payment,step:${b.name}}`, 'p(99)');
    const ep99 = val(`pix_e2e_observed{step:${b.name}}`, 'p(99)');
    const to = val(`pix_e2e_observed_timeout{step:${b.name}}`, 'count') || 0;
    rows.push(
      `${b.name.padEnd(7)} ${String(b.rate).padEnd(12)} ${String(acc).padStart(7)} ${String(rej).padStart(8)} ${String(err).padStart(6)} ${rate
        .toFixed(0)
        .padStart(14)} ${ms(cp99).padStart(15)} ${ms(ep99).padStart(20)} ${String(to).padStart(14)}`,
    );
    csv.push([b.name, b.rate, dur, acc, rej, err, rate.toFixed(1), ms(cp99), ms(ep99), to].join(','));
  }
  const dropped = val('dropped_iterations', 'count') || 0;
  rows.push('', `Iterações descartadas pelo k6 (sem VU livre; a taxa pedida não foi gerada): ${dropped}`, '');

  return {
    ...base,
    // O CSV vai no stdout (entre marcadores) porque o pod do Job termina logo: ramp.sh extrai dos logs.
    stdout:
      base.stdout +
      '\nPor degrau (tag step, medido pelo k6):\n' +
      rows.join('\n') +
      '\n\n=====CSV-DEGRAUS=====\n' +
      csv.join('\n') +
      '\n=====FIM-CSV=====\n',
  };
}

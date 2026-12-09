// Smoke test do Urubu do Pix: 10 pagamentos/s por 30 s, só para checar o ambiente rapidamente.
// Não é o teste do C3 (o veredito do C3 não se aplica aqui).
//
// Rodar no Compose:  docker compose --profile load run --rm k6 run /scripts/smoke.js

import { createScenario } from './lib.js';

const teste = createScenario({
  rate: 10,
  duration: '30s',
  usersPerPsp: 50,
  preAllocatedVUs: 20,
  maxVUs: 100,
  observeFraction: 0.1, // amostra maior, para exercitar o polling em poucos segundos
});

export const options = teste.options;

export function setup() {
  return teste.setup();
}

export default function (tokens) {
  teste.iterate(tokens);
}

export function handleSummary(data) {
  return teste.handleSummary(data, {
    title: 'smoke (10/s por 30 s)',
    jsonPath: '/scripts/results/summary-smoke.json',
    checkC3: false,
  });
}

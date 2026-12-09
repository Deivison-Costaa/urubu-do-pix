// Teste de carga do critério C3 do Urubu do Pix:
// p99 fim a fim <= 2 s a 300 pagamentos/s durante 10 min.
//
// Rodar no Compose:  docker compose --profile load run --rm k6 run /scripts/pix.js
// Variáveis de ambiente e leitura do resultado: tests/load/README.md.

import { createScenario } from './lib.js';

const teste = createScenario({
  rate: 300,
  duration: '10m',
  usersPerPsp: 50,
  preAllocatedVUs: 200,
  maxVUs: 1000,
  observeFraction: 0.01, // 1% das iterações também medem o estado final pelo cliente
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
    title: 'teste de carga do critério C3',
    jsonPath: '/scripts/results/summary.json',
    checkC3: true,
  });
}

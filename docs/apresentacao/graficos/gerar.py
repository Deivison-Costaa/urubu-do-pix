"""Gera os gráficos e diagramas da apresentação do Projeto 03 (SVG).

Todo número vem dos arquivos de docs/resultados/; nada é digitado aqui,
exceto o que é configuração do sistema (meta do C3, por exemplo) ou texto.

Uso, da raiz do repositório:

    python docs/apresentacao/graficos/gerar.py            # grava os SVG
    python docs/apresentacao/graficos/gerar.py --png DIR  # e também PNG de conferência em DIR

Precisa de Python 3 com matplotlib (testado com 3.10). As fontes estão em
docs/apresentacao/fontes/ e o texto vira contorno no SVG, então os arquivos
abrem iguais em qualquer máquina, sem internet.
"""

from __future__ import annotations

import argparse
import csv
import re
from pathlib import Path

import matplotlib

matplotlib.use("Agg")
import matplotlib.pyplot as plt  # noqa: E402
from matplotlib import font_manager as fm  # noqa: E402
from matplotlib.patches import FancyArrowPatch, FancyBboxPatch, Rectangle  # noqa: E402

AQUI = Path(__file__).resolve().parent
RAIZ = AQUI.parents[2]
RES = RAIZ / "docs" / "resultados"
FONTES = AQUI.parent / "fontes"

# ---------------------------------------------------------------- estilo

COR = {
    "papel": "#ffffff",
    "nanquim": "#14213d",
    "grafite": "#4f5b70",
    "grade": "#e3e7ee",
    "eixo": "#c3cad6",
    "nevoa": "#eef2f7",
    "azul": "#1d5fa8",
    "ocre": "#c47a12",
    "violeta": "#7a4fc0",
    "carmim": "#b42318",
    "verde": "#17784a",
    "alvo": "#8c96a8",
    # rampa ordinal (um matiz, claro para escuro) para percentis
    "p_claro": "#8fb3df",
    "p_medio": "#3d78bf",
    "p_escuro": "#123e73",
}

TEXTO = FONTES / "Archivo-Regular.ttf"
TEXTO_B = FONTES / "Archivo-Bold.ttf"
ROTULO = FONTES / "Archivo-SemiBoldSemiExpanded.ttf"
MONO = FONTES / "AtkinsonHyperlegibleMono-Medium.ttf"

for f in FONTES.glob("*.ttf"):
    fm.fontManager.addfont(str(f))

F_TEXTO = fm.FontProperties(fname=str(TEXTO))
F_TEXTO_B = fm.FontProperties(fname=str(TEXTO_B))
F_ROTULO = fm.FontProperties(fname=str(ROTULO))
F_MONO = fm.FontProperties(fname=str(MONO))

plt.rcParams.update(
    {
        "font.family": ["Archivo", "Archivo SemiExpanded"],
        "font.size": 18,
        "svg.fonttype": "path",
        "axes.edgecolor": COR["eixo"],
        "axes.labelcolor": COR["grafite"],
        "axes.linewidth": 1,
        "xtick.color": COR["grafite"],
        "ytick.color": COR["grafite"],
        "xtick.labelsize": 17,
        "ytick.labelsize": 17,
        "text.color": COR["nanquim"],
        "figure.facecolor": COR["papel"],
        "axes.facecolor": COR["papel"],
        "savefig.facecolor": COR["papel"],
        "lines.solid_capstyle": "round",
        "lines.solid_joinstyle": "round",
    }
)

PX = 1 / 72  # 1 pt do matplotlib = 1 px no slide (1280 x 720)


def figura(largura_px: float, altura_px: float):
    return plt.figure(figsize=(largura_px * PX, altura_px * PX))


def br(valor: float, casas: int = 0) -> str:
    """Número no formato brasileiro: 1.234,5."""
    s = f"{valor:,.{casas}f}"
    return s.replace(",", "X").replace(".", ",").replace("X", ".")


def eixo_limpo(ax, grade_x=True, grade_y=False):
    for lado in ("top", "right", "left"):
        ax.spines[lado].set_visible(False)
    ax.spines["bottom"].set_color(COR["eixo"])
    ax.tick_params(length=0, pad=8)
    if grade_x:
        ax.grid(axis="x", color=COR["grade"], linewidth=1)
    if grade_y:
        ax.grid(axis="y", color=COR["grade"], linewidth=1)
    ax.set_axisbelow(True)


def barra(ax, y, x0, largura, altura, cor, raio=4):
    """Barra horizontal com a ponta de dados arredondada e a base reta."""
    if largura <= 0:
        return
    ax.add_patch(Rectangle((x0, y - altura / 2), largura, altura, facecolor=cor, edgecolor="none"))


def ler(caminho: Path) -> str:
    return caminho.read_text(encoding="utf-8")


def numero(padrao: str, texto: str, grupo: int = 1) -> float:
    m = re.search(padrao, texto, re.M)
    if not m:
        raise SystemExit(f"padrão não encontrado: {padrao}")
    return float(m.group(grupo))


# ---------------------------------------------------------------- dados

def dados_c3(nome: str) -> dict:
    t = ler(RES / nome)
    med_criacao, p95_criacao = (
        numero(r"create_payment med / p\(95\) : ([\d.]+) ms", t),
        numero(r"create_payment med / p\(95\) : [\d.]+ ms / ([\d.]+) ms", t),
    )
    m = re.search(r"med / p\(90\) / p\(99\)\s+: ([\d.]+) ms / ([\d.]+) ms / ([\d.]+) ms", t)
    return {
        "criacao_p50": med_criacao,
        "criacao_p95": p95_criacao,
        "criacao_p99": numero(r"create_payment p\(99\)\s+: ([\d.]+) ms", t),
        "cliente_p50": float(m.group(1)),
        "cliente_p90": float(m.group(2)),
        "cliente_p99": float(m.group(3)),
        "servidor_p99": numero(r"^\s*p99: ([\d.]+) s", t) * 1000,
        "aceitos": numero(r"aceitos \(202\)\s+: (\d+)", t),
        "erros": numero(r"^\s*erros\s+: (\d+)", t),
    }


def dados_caos() -> list[dict]:
    t = ler(RES / "caos-2026-11.txt")
    blocos = dict(re.findall(r"=== RUN   (Test\w+)\n(.*?)--- PASS", t, re.S))
    saida = []

    def estados(bloco):
        m = re.search(
            r"(\d+) pagamentos consultados em [\d.]+m?s: COMPLETED=(\d+) REFUNDED=(\d+) REJECTED=(\d+) PENDING/sem resposta=(\d+)",
            bloco,
        )
        return {k: int(v) for k, v in zip(("total", "liquidados", "devolvidos", "rejeitados", "pendentes"), m.groups())}

    b = blocos["TestC4PartitionPayeePSP"]
    e = estados(b)
    e["particao_s"] = numero(r"reconectado após (\d+)s de partição", b)
    e["afetados"] = numero(r"todos os (\d+) pagamentos afetados", b)
    e["final_s"] = numero(r"afetados em estado final ([\d.]+)s após a reconexão", b)
    e["rotulo"] = f"C4: Gavião (psp-b) isolado da rede por {br(e['particao_s'])} s"
    e["detalhe"] = f"{br(e['afetados'])} afetados, em estado final {br(e['final_s'], 1)} s após reconectar"
    saida.append(e)

    b = blocos["TestSPICrash"]
    e = estados(b)
    fora = numero(r"spi reiniciado \(docker start\) após ([\d.]+)s fora do ar", b)
    e["rotulo"] = f"SPI derrubado (docker kill), {br(fora, 1)} s fora"
    e["detalhe"] = "todos liquidados"
    saida.append(e)

    b = blocos["TestPayeePSPCrash"]
    e = estados(b)
    fora = numero(r"psp-c reiniciado \(docker start\) após ([\d.]+)s fora do ar", b)
    e["rotulo"] = f"Coruja (psp-c) derrubado, {br(fora, 1)} s fora"
    e["detalhe"] = f"{br(e['devolvidos'])} devolvidos pelo prazo de aceite"
    saida.append(e)

    b = blocos["TestPayerDatabaseRestart"]
    e = estados(b)
    e["rotulo"] = "Postgres do Carcará (pg-psp-a) reiniciado"
    e["detalhe"] = "todos liquidados"
    saida.append(e)

    b = blocos["TestC5AntifraudeDown"]
    e = estados(b)
    cb = numero(r"circuit breaker aberto (\d+)ms", b)
    e["rotulo"] = "C5: antifraude fora do ar"
    e["detalhe"] = f"circuit breaker aberto em {br(cb)} ms"
    saida.append(e)

    b = blocos["TestHedgingUnderLatency"]
    e = estados(b)
    h = re.search(r"psp_antifraude_hedges_total: (\d+) -> (\d+)", b)
    e["rotulo"] = "Antifraude lento (latência no Toxiproxy)"
    e["detalhe"] = f"{br(int(h.group(2)) - int(h.group(1)))} segundas tentativas (hedging)"
    saida.append(e)
    return saida


def dados_canary() -> dict:
    t = ler(RES / "canary-2026-11.txt")
    m = re.search(r"canary bom promovido a 100% e Healthy em (\d+)m(\d+)s", t)
    return {
        "bom_s": int(m.group(1)) * 60 + int(m.group(2)),
        "abort_s": numero(r"até o abort: ([\d.]+)s", t),
        "estavel_s": numero(r"tráfego 100% estável\): ([\d.]+)s", t),
    }


SERVICOS = ["psp-a", "psp-b", "psp-c", "spi", "dict", "antifraude", "gateway", "opa"]


def dados_rampa(nome: str) -> dict:
    linhas = list(csv.DictReader((RES / nome).open(encoding="utf-8")))
    d = {"t": [], "alvo": [], "aceitos": [], "p99": [], "replicas": []}

    def f(v):
        return float(v) if v not in ("", None) else float("nan")

    for r in linhas:
        if int(r["ramp_t_s"]) == 0 and f(r["target_rate"]) == 0:
            continue  # antes de a rampa começar
        d["t"].append(int(r["ramp_t_s"]))
        d["alvo"].append(f(r["target_rate"]))
        d["aceitos"].append(f(r["psp_post_202_rate"]))
        d["p99"].append(f(r["e2e_p99_s"]))
        d["replicas"].append(sum(int(r[f"replicas_{s}"]) for s in SERVICOS))
    return d


def dados_distribuido() -> list[dict]:
    caminho = RES / "distribuido" / "medicoes-2026-12-09.csv"
    return list(csv.DictReader(caminho.open(encoding="utf-8")))


# ---------------------------------------------------------------- gráficos

def nota(fig, texto, y=0.0, x=0.0, tamanho=16):
    """Rodapé do gráfico (fonte dos dados): letra pequena, mas não abaixo de 16 px no slide."""
    fig.text(x, y, texto, fontproperties=F_TEXTO, fontsize=tamanho, color=COR["grafite"], ha="left", va="bottom",
             linespacing=1.25)


def largura_px(fig, texto, fp, tam) -> float:
    """Largura de um texto em px do slide (1 pt do matplotlib = 1 px)."""
    r = fig.canvas.get_renderer()
    t = fig.text(0, 0, texto, fontproperties=fp, fontsize=tam)
    w = t.get_window_extent(renderer=r).width * 72 / fig.dpi
    t.remove()
    return w


def legenda(fig, y, itens, x0=0.0, tam=19, gap=34):
    """Legenda numa linha: itens (tipo, cor, texto), tipo em quadrado, linha, tracejado, anel ou ponto."""
    W, H = fig.get_figwidth() * 72, fig.get_figheight() * 72
    ax = fig.add_axes([0, y - 15 / H, 1, 30 / H])  # 1 unidade = 1 px; y é o centro da linha
    ax.axis("off")
    ax.set_xlim(0, W)
    ax.set_ylim(-15, 15)
    x = x0
    for tipo, cor, texto in itens:
        if tipo == "quadrado":
            ax.add_patch(Rectangle((x, -8), 16, 16, color=cor))
            x += 24
        elif tipo in ("linha", "tracejado"):
            ax.plot([x, x + 30], [0, 0], color=cor, linewidth=3 if tipo == "linha" else 2,
                    linestyle="-" if tipo == "linha" else (0, (4, 3)))
            x += 40
        elif tipo == "anel":
            ax.scatter([x + 9], [0], s=300, facecolors=COR["papel"], edgecolors=cor, linewidths=3)
            x += 28
        elif tipo == "ponto":
            ax.scatter([x + 9], [0], s=170, color=cor, edgecolors=COR["papel"], linewidths=2)
            x += 28
        ax.text(x, 0, texto, fontproperties=F_TEXTO, fontsize=tam, color=COR["nanquim"], va="center", ha="left")
        x += largura_px(fig, texto, F_TEXTO, tam) + gap


def g_c3_antes_depois(saida: Path):
    antes = dados_c3("c3-carga-tentativa-1.txt")["servidor_p99"] / 1000
    depois = dados_c3("c3-carga-tentativa-2.txt")["servidor_p99"] / 1000
    final = dados_c3("c3-carga-2026-11.txt")["servidor_p99"] / 1000
    linhas = [
        ("09/10, primeira medição", antes, COR["carmim"]),
        ("09/10, depois das duas correções (relay por polling e reserva em 16 partes)", depois, COR["azul"]),
        ("30/11, versão final", final, COR["azul"]),
    ]
    W, H = 1136, 440
    fig = figura(W, H)
    ax = fig.add_axes([0.012, 0.2, 0.92, 0.78])
    eixo_limpo(ax)
    n = len(linhas)
    for i, (rotulo, v, cor) in enumerate(linhas):
        y = n - 1 - i
        barra(ax, y, 0, v, 0.3, cor)
        ax.text(0, y + 0.24, rotulo, fontproperties=F_TEXTO, fontsize=22, color=COR["nanquim"], va="bottom",
                bbox=dict(facecolor=COR["papel"], edgecolor="none", pad=1), zorder=5)
        casas = 1 if v >= 10 else 3
        ax.text(v + 0.45, y, f"{br(v, casas)} s", fontproperties=F_ROTULO, fontsize=26, color=COR["nanquim"],
                va="center", bbox=dict(facecolor=COR["papel"], edgecolor="none", pad=1), zorder=5)
    ax.axvline(2, color=COR["nanquim"], linewidth=1.5, linestyle=(0, (4, 3)), ymin=0, ymax=0.96)
    ax.text(2.4, n + 0.02, "meta do C3: 2 s", fontproperties=F_TEXTO_B, fontsize=20, color=COR["nanquim"], va="top")
    ax.set_xlim(0, 31)
    ax.set_ylim(-0.45, n + 0.05)
    ax.set_yticks([])
    ax.set_xticks([0, 10, 20, 30])
    ax.set_xticklabels(["0", "10 s", "20 s", "30 s"])
    ax.tick_params(labelsize=18)
    nota(fig, "p99 fim a fim no servidor (pix_e2e_latency_seconds), 300 Pix/s por 10 min.\n"
              "Fonte: c3-carga-tentativa-1.txt, c3-carga-tentativa-2.txt e c3-carga-2026-11.txt")
    salvar(fig, saida / "c3-p99-antes-depois")


def g_c3_percentis(saida: Path):
    out = dados_c3("c3-carga-tentativa-2.txt")
    nov = dados_c3("c3-carga-2026-11.txt")
    W, H = 1136, 450
    fig = figura(W, H)
    linhas = [("p50 no cliente", "cliente_p50"), ("p90 no cliente", "cliente_p90"),
              ("p99 no cliente", "cliente_p99"), ("p99 no servidor", "servidor_p99")]
    esq = (max(largura_px(fig, r, F_TEXTO, 21) for r, _ in linhas) + 26) / W
    ax = fig.add_axes([esq, 0.2, 0.97 - esq, 0.62])
    eixo_limpo(ax)
    n = len(linhas)
    xmax = 1100
    for i, (rot, chave) in enumerate(linhas):
        y = n - 1 - i
        a, b = out[chave], nov[chave]
        ax.plot([a, b], [y, y], color=COR["eixo"], linewidth=2.5, zorder=1)
        ax.scatter([a], [y], s=420, facecolors=COR["papel"], edgecolors=COR["ocre"], linewidths=3, zorder=2)
        ax.scatter([b], [y], s=190, color=COR["azul"], edgecolors=COR["papel"], linewidths=2, zorder=3)
        ax.text(b + 32, y, f"{br(b)} ms", fontproperties=F_ROTULO, fontsize=22, color=COR["nanquim"], va="center")
        # o valor de outubro só aparece quando o ponto se separa do de novembro
        if abs(b - a) > 100:
            ax.text(a, y - 0.3, f"{br(a)} ms", fontproperties=F_TEXTO, fontsize=18, color=COR["grafite"],
                    va="top", ha="center")
    ax.set_yticks(range(n))
    ax.set_yticklabels([r for r, _ in reversed(linhas)], fontproperties=F_TEXTO, fontsize=21, color=COR["nanquim"])
    ax.set_ylim(-0.8, n - 0.4)
    ax.set_xlim(0, xmax)
    ax.set_xticks([0, 500, 1000])
    ax.set_xticklabels(["0", "0,5 s", "1 s"])
    ax.tick_params(axis="x", labelsize=18)
    legenda(fig, 0.94, [("anel", COR["ocre"], "09/10, depois das correções"),
                        ("ponto", COR["azul"], "30/11, versão final")], x0=esq * W)
    nota(fig, "Fim a fim a 300 Pix/s por 10 min. Cliente: k6, amostra de 1%, consulta a cada ~200 ms. "
              "Servidor: pix_e2e_latency_seconds.\nFonte: c3-carga-tentativa-2.txt e c3-carga-2026-11.txt")
    salvar(fig, saida / "c3-percentis")


def g_caos(saida: Path):
    linhas = dados_caos()
    W, H = 1136, 480
    fig = figura(W, H)
    t_rot, t_det = 21, 18
    col = max(max(largura_px(fig, e["rotulo"], F_TEXTO_B, t_rot), largura_px(fig, e["detalhe"], F_TEXTO, t_det))
              for e in linhas) + 36
    ax = fig.add_axes([col / W, 0.1, (W - col - 90) / W, 0.78])
    for lado in ("top", "right", "left", "bottom"):
        ax.spines[lado].set_visible(False)
    ax.set_xticks([])
    ax.set_yticks([])
    n = len(linhas)
    alt = 0.44
    for i, e in enumerate(linhas):
        y = n - 1 - i
        liq, dev = e["liquidados"], e["devolvidos"]
        barra(ax, y, 0, liq, alt, COR["azul"])
        if dev:
            gap = 12  # ~2 px de papel entre os segmentos
            barra(ax, y, liq + gap, dev - gap, alt, COR["ocre"])
        ax.text(e["total"] + 35, y, br(e["total"]), fontproperties=F_ROTULO, fontsize=22, va="center", color=COR["nanquim"])
        ax.text(-col / W / ((W - col - 90) / W) + 0.0, y + 0.03, e["rotulo"], transform=ax.get_yaxis_transform(),
                fontproperties=F_TEXTO_B, fontsize=t_rot, color=COR["nanquim"], va="bottom", ha="left")
        ax.text(-col / W / ((W - col - 90) / W) + 0.0, y - 0.03, e["detalhe"], transform=ax.get_yaxis_transform(),
                fontproperties=F_TEXTO, fontsize=t_det, color=COR["grafite"], va="top", ha="left")
    ax.axvline(0, color=COR["eixo"], linewidth=1.5)
    ax.set_ylim(-0.55, n - 0.45)
    ax.set_xlim(0, max(e["total"] for e in linhas) * 1.02)
    legenda(fig, 0.955, [("quadrado", COR["azul"], "liquidado (COMPLETED)"),
                         ("quadrado", COR["ocre"], "devolvido ao pagador (REFUNDED)")], x0=col)
    pend = sum(e["pendentes"] for e in linhas)
    nota(fig, f"Pagamentos aceitos durante cada cenário, pelo estado final. Pendentes no fim: {pend} em todos. "
              "Fonte: caos-2026-11.txt (make chaos, 30/11/2026)")
    salvar(fig, saida / "caos-estados-finais")


def g_canary(saida: Path):
    d = dados_canary()
    fig = figura(1136, 260)
    ax = fig.add_axes([0.015, 0.25, 0.955, 0.7])
    eixo_limpo(ax)
    alt = 0.34
    barra(ax, 1, 0, d["bom_s"], alt, COR["azul"])
    barra(ax, 0, 0, d["abort_s"], alt, COR["carmim"])
    ax.text(0, 1 + alt / 2 + 0.1, "Versão boa", fontproperties=F_TEXTO_B, fontsize=20, va="bottom")
    ax.text(0, 0 + alt / 2 + 0.1, "Versão com 5% de erro", fontproperties=F_TEXTO_B, fontsize=20, va="bottom")
    mm, ss = divmod(d["bom_s"], 60)
    ax.text(d["bom_s"] + 2, 1, f"promovida a 100% em {mm} min {ss:02d} s", fontproperties=F_ROTULO, fontsize=21, va="center")
    ax.text(d["abort_s"] + 2, 0, f"abortada sozinha em {br(d['abort_s'], 1)} s", fontproperties=F_ROTULO, fontsize=21, va="center")
    ax.set_yticks([])
    ax.set_ylim(-0.4, 1.85)
    ax.set_xlim(0, 200)
    ticks = [0, 40, 80, 120, 160]
    ax.set_xticks(ticks)
    ax.set_xticklabels(["0"] + [f"{t} s" for t in ticks[1:]])
    ax.tick_params(labelsize=18)
    nota(fig, "Tempo desde o início do rollout; a análise lê o Prometheus a cada 20 s. Fonte: canary-2026-11.txt")
    salvar(fig, saida / "canary")


def g_rampa(saida: Path):
    a = dados_rampa("rampa-A-evidencias.csv")
    b = dados_rampa("rampa-B2-evidencias.csv")
    W, H = 1136, 470
    fig = figura(W, H)
    esq = 78 / W
    larg = 1 - esq - 16 / W
    ax1 = fig.add_axes([esq, 0.50, larg, 0.33])
    ax2 = fig.add_axes([esq, 0.17, larg, 0.21], sharex=ax1)
    series = [(a, COR["ocre"]), (b, COR["azul"])]
    for ax in (ax1, ax2):
        eixo_limpo(ax, grade_x=False, grade_y=True)
        ax.tick_params(labelsize=18)
    ax1.spines["bottom"].set_visible(False)

    # o alvo do k6 só enquanto a rodada mais longa ainda gerava carga
    ultimo = max(i for i, v in enumerate(b["aceitos"]) if v > 5)
    ax1.step(b["t"][: ultimo + 1], b["alvo"][: ultimo + 1], where="post", color=COR["alvo"], linewidth=2,
             linestyle=(0, (4, 3)))
    for d, cor in series:
        ax1.plot(d["t"], d["aceitos"], color=cor, linewidth=3)
        ax2.plot(d["t"], d["p99"], color=cor, linewidth=3)
    ax1.set_ylim(0, 1700)
    ax1.set_yticks([0, 500, 1000, 1500])
    ax1.set_yticklabels([br(v) for v in [0, 500, 1000, 1500]])
    ax2.set_ylim(0, 32)
    ax2.set_yticks([0, 10, 20, 30])
    ax2.set_yticklabels(["0", "10 s", "20 s", "30 s"])
    ax2.axhline(2, color=COR["nanquim"], linewidth=1.5, linestyle=(0, (4, 3)))
    ax2.text(498, 3, "meta: 2 s", fontproperties=F_TEXTO_B, fontsize=18, color=COR["nanquim"], ha="right", va="bottom")
    ax2.set_xlim(0, 500)
    ax2.set_xticks([0, 120, 240, 360, 480])
    ax2.set_xticklabels(["0", "2 min", "4 min", "6 min", "8 min"])
    ax1.tick_params(labelbottom=False)
    for ax, t in [(ax1, "Pagamentos aceitos por segundo"), (ax2, "p99 fim a fim no servidor")]:
        ax.text(-esq * W / (larg * W), 1.07, t, transform=ax.transAxes, fontproperties=F_TEXTO_B, fontsize=20, va="bottom")

    rep_a = sorted(set(a["replicas"]))
    rep_b = (min(b["replicas"]), max(b["replicas"]))
    legenda(fig, 0.955, [("linha", COR["azul"], f"com HPA e KEDA ({rep_b[0]} a {rep_b[1]} réplicas)"),
                         ("linha", COR["ocre"], f"sem autoscaling ({'/'.join(map(str, rep_a))} réplicas, 1 por serviço)"
                          if rep_a == [len(SERVICOS)] else f"sem autoscaling ({'/'.join(map(str, rep_a))} réplicas)"),
                         ("tracejado", COR["alvo"], "carga pedida")], x0=0, tam=19)
    nota(fig, "Tempo desde o início da rampa (degraus de 2 min), kind numa máquina só, 10/10/2026. "
              "Réplicas somando os 8 serviços.\nFonte: rampa-A-evidencias.csv e rampa-B2-evidencias.csv")
    salvar(fig, saida / "rampa-autoscaling")


def g_distribuido(saida: Path):
    linhas = dados_distribuido()
    W, H = 1136, 450
    fig = figura(W, H)
    onde = {"S1": "tudo no PC", "S2": "k6 no notebook", "S3": "Coruja no notebook"}
    rot = []
    for r in linhas:
        modo = f" ({r['modo_notebook']})" if r["modo_notebook"] else ""
        rot.append(f"{r['cenario']}: {onde[r['cenario']]}{modo}")
    col = max(largura_px(fig, r, F_TEXTO, 20) for r in rot) + 26
    ax = fig.add_axes([col / W, 0.19, (W - col - 20) / W, 0.66])
    eixo_limpo(ax)
    n = len(linhas)
    alt, d = 0.3, 0.17
    for i, r in enumerate(linhas):
        y = n - 1 - i
        for chave, cor, dy in (("servidor_p99_ms", COR["azul"], d), ("cliente_p99_ms", COR["ocre"], -d)):
            v = float(r[chave])
            barra(ax, y + dy, 0, v, alt, cor)
            ax.text(v + 14, y + dy, f"{br(v)} ms", fontproperties=F_ROTULO, fontsize=19, color=COR["nanquim"], va="center")
    ax.set_yticks(range(n))
    ax.set_yticklabels(list(reversed(rot)), fontproperties=F_TEXTO, fontsize=20, color=COR["nanquim"])
    ax.set_ylim(-0.6, n - 0.4)
    ax.set_xlim(0, 1100)
    ax.set_xticks([0, 500, 1000])
    ax.set_xticklabels(["0", "500 ms", "1 s"])
    ax.tick_params(axis="x", labelsize=18)
    legenda(fig, 0.94, [("quadrado", COR["azul"], "p99 fim a fim no servidor (Prometheus)"),
                        ("quadrado", COR["ocre"], "p99 no cliente (k6, amostra de 1%)")], x0=col)
    nota(fig, "300 Pix/s por 3 min em cada cenário; 0 erros e auditor 7/7 OK em todos.\n"
              "Fonte: docs/resultados/distribuido/medicoes-2026-12-09.csv")
    salvar(fig, saida / "distribuido")


# ---------------------------------------------------------------- diagramas

def caixa(ax, x, y, w, h, titulo, sub=None, cor=None, texto=None, fundo=None, borda=None, tam=20, tam_sub=16.5):
    cor = cor or COR["nanquim"]
    ax.add_patch(FancyBboxPatch((x, y), w, h, boxstyle="round,pad=0,rounding_size=6",
                                facecolor=fundo or COR["papel"], edgecolor=borda or cor, linewidth=2))
    cy = y + h / 2
    if sub:
        cy += sub.count("\n") * tam_sub * 1.15 / 2  # centra o bloco inteiro (título + linhas do subtítulo)
        ax.text(x + w / 2, cy + 3, titulo, fontproperties=F_ROTULO, fontsize=tam, color=texto or COR["nanquim"], ha="center", va="bottom")
        ax.text(x + w / 2, cy - 3, sub, fontproperties=F_TEXTO, fontsize=tam_sub, color=COR["grafite"], ha="center", va="top", linespacing=1.15)
    else:
        ax.text(x + w / 2, cy, titulo, fontproperties=F_ROTULO, fontsize=tam, color=texto or COR["nanquim"], ha="center", va="center")


def seta(ax, a, b, cor=None, estilo="-", ambos=False, larg=2):
    cor = cor or COR["nanquim"]
    p = FancyArrowPatch(a, b, arrowstyle=("<|-|>" if ambos else "-|>") + ",head_length=9,head_width=5.5",
                        color=cor, linewidth=larg, linestyle=estilo, shrinkA=0, shrinkB=0, mutation_scale=1)
    ax.add_patch(p)


def rotulo(ax, x, y, texto, ha="center", va="bottom", cor=None, negrito=False, tam=16):
    ax.text(x, y, texto, fontproperties=F_TEXTO_B if negrito else F_TEXTO, fontsize=tam, color=cor or COR["grafite"],
            ha=ha, va=va, linespacing=1.05)


def regiao(ax, x, y, w, h, nome):
    ax.add_patch(FancyBboxPatch((x, y), w, h, boxstyle="round,pad=0,rounding_size=10",
                                facecolor=COR["nevoa"], edgecolor="none"))
    ax.text(x + 12, y + h - 10, nome, fontproperties=F_TEXTO_B, fontsize=17, color=COR["grafite"], ha="left", va="top")


def d_containers(saida: Path):
    """Modelo C4, nível 2: os containers do compose.yaml e como se falam."""
    W, H = 1136, 500
    fig = figura(W, H)
    ax = fig.add_axes([0, 0, 1, 1])
    ax.set_xlim(0, W)
    ax.set_ylim(0, H)
    ax.axis("off")

    # regiões (as redes do Compose)
    regiao(ax, 122, 52, 224, 440, "Borda (rede borda)")
    regiao(ax, 378, 52, 224, 440, "Bancos (PSPs)")
    regiao(ax, 736, 52, 400, 440, "Núcleo (rede nucleo)")

    linhas = [384, 280, 176]  # base das caixas, de cima para baixo
    hc = 66
    meio = [y + hc / 2 for y in linhas]

    caixa(ax, 0, meio[1] - 29, 96, 58, "Cliente", fundo=COR["nanquim"], borda=COR["nanquim"], texto=COR["papel"])

    # borda
    caixa(ax, 134, linhas[0], 200, hc, "keycloak", "OIDC, emite o JWT")
    caixa(ax, 134, linhas[1], 200, hc, "gateway", "Envoy: JWT, rate limit")
    caixa(ax, 134, linhas[2], 200, hc, "opa", "autoriza (Rego)")

    # bancos
    for (t, s_), y in zip([("psp-a  Carcará", "ISPB 00000001"), ("psp-b  Gavião", "ISPB 00000002"),
                           ("psp-c  Coruja", "ISPB 00000003")], linhas):
        caixa(ax, 390, y, 200, hc, t, s_)
    rotulo(ax, 490, 118, "mesmo código, um\nPostgres por banco", va="center")

    # núcleo: duas colunas
    c1, w1 = 748, 182
    c2, w2 = 966, 160
    caixa(ax, c1, linhas[0], w1, hc, "dict", "chave Pix, Redis")
    caixa(ax, c1, linhas[1], w1, hc, "antifraude", "sem estado")
    caixa(ax, c1, 112, w1, linhas[2] + hc - 112, "redpanda", "API Kafka\npix.orders\npix.responses\npix.psp.<ISPB>", tam_sub=16)
    caixa(ax, c2, 150, w2, hc, "spi", "SAGA e reservas", fundo="#dbe7f6", borda=COR["azul"])
    caixa(ax, c2, linhas[0], w2, hc, "auditor", "7 invariantes")
    rotulo(ax, c2 + w2 / 2, 140, "spi e dict com\nPostgres próprio", va="top")

    # HTTP com mTLS: linha cheia; Kafka: tracejada azul
    seta(ax, (60, meio[1] + 29), (134, meio[0]))
    rotulo(ax, 84, meio[0] - 6, "login", ha="right", va="top")
    seta(ax, (96, meio[1]), (134, meio[1]))
    rotulo(ax, 48, meio[1] - 36, "HTTP\n+ JWT", va="top")
    seta(ax, (234, linhas[1]), (234, linhas[2] + hc))
    rotulo(ax, 242, (linhas[1] + linhas[2] + hc) / 2, "ext_authz", ha="left", va="center")
    seta(ax, (334, meio[1]), (390, meio[1]))
    seta(ax, (590, meio[0]), (c1, meio[0]))
    rotulo(ax, (590 + c1) / 2, meio[0] + 5, "síncrono")
    seta(ax, (590, meio[1]), (c1, meio[1]))
    rotulo(ax, (590 + c1) / 2, meio[1] + 5, "circuit breaker\ne hedging")
    seta(ax, (590, meio[2]), (c1, meio[2]), cor=COR["azul"], estilo=(0, (5, 3)), ambos=True)
    rotulo(ax, (590 + c1) / 2, meio[2] + 6, "Outbox", cor=COR["azul"], negrito=True)
    seta(ax, (c1 + w1, 180), (c2, 180), cor=COR["azul"], estilo=(0, (5, 3)), ambos=True)
    seta(ax, (c2 + w2 / 2, linhas[0]), (c2 + w2 / 2, 150 + hc), larg=1.5)
    rotulo(ax, c2 + w2 / 2 + 8, (linhas[0] + 150 + hc) / 2, "só lê,\nvia mTLS", ha="left", va="center")

    # legenda e observabilidade
    ax.plot([122, 160], [20, 20], color=COR["nanquim"], linewidth=2)
    rotulo(ax, 168, 20, "HTTP com mTLS", ha="left", va="center")
    ax.plot([318, 356], [20, 20], color=COR["azul"], linewidth=2, linestyle=(0, (5, 3)))
    rotulo(ax, 364, 20, "mensagem pelo Kafka (o que mexe em saldo)", ha="left", va="center")
    rotulo(ax, W, 20, "Prometheus, Grafana e Jaeger observam todos", ha="right", va="center")
    salvar(fig, saida / "arquitetura-containers")


def d_saga(saida: Path):
    """Sequência da SAGA com hold (ADR-0001), do débito da Ana ao crédito da Carla."""
    W, H = 720, 500
    fig = figura(W, H)
    ax = fig.add_axes([0, 0, 1, 1])
    ax.set_xlim(0, W)
    ax.set_ylim(0, H)
    ax.axis("off")
    xs = {"A": 105, "S": 360, "B": 615}
    topo = 498
    for k, t, s_ in [("A", "Carcará", "pagador"), ("S", "SPI", "liquidante"), ("B", "Gavião", "recebedor")]:
        x = xs[k]
        escuro = k == "S"
        ax.add_patch(FancyBboxPatch((x - 95, topo - 58), 190, 58, boxstyle="round,pad=0,rounding_size=6",
                                    facecolor=COR["nanquim"] if escuro else COR["papel"], edgecolor=COR["nanquim"], linewidth=2))
        ax.text(x, topo - 27, t, fontproperties=F_ROTULO, fontsize=20, color=COR["papel"] if escuro else COR["nanquim"],
                ha="center", va="bottom")
        ax.text(x, topo - 31, s_, fontproperties=F_TEXTO, fontsize=16.5, color="#c9d3e6" if escuro else COR["grafite"],
                ha="center", va="top")
        ax.plot([x, x], [topo - 58, 34], color=COR["eixo"], linewidth=2, zorder=0)

    def nota_caixa(x, y, texto, destaque=False):
        ax.text(x, y, texto, fontproperties=F_TEXTO_B if destaque else F_TEXTO, fontsize=16.5, color=COR["nanquim"],
                ha="center", va="center", linespacing=1.15, zorder=4,
                bbox=dict(boxstyle="round,pad=0.35,rounding_size=0.3", facecolor="#dbe7f6" if destaque else COR["nevoa"],
                          edgecolor="none"))

    def numero_em(x, y, n):
        ax.scatter([x], [y], s=470, color=COR["azul"], zorder=5, edgecolors=COR["papel"], linewidths=2)
        ax.text(x, y - 1, str(n), fontproperties=F_ROTULO, fontsize=16, color=COR["papel"], ha="center", va="center", zorder=6)

    def msg(n, de, para, y, texto):
        a, b = xs[de], xs[para]
        seta(ax, (a, y), (b, y))
        ax.text((a + b) / 2, y + 6, texto, fontproperties=F_MONO, fontsize=16, color=COR["nanquim"], ha="center", va="bottom")
        numero_em(a, y, n)

    nota_caixa(xs["A"], 400, "debita Ana\n+ Outbox")
    msg(1, "A", "S", 352, "PaymentOrder")
    nota_caixa(xs["S"], 306, "hold na reserva do Carcará\nAWAITING_ACCEPT, prazo de 10 s", destaque=True)
    msg(2, "S", "B", 250, "CreditRequest")
    nota_caixa(xs["B"], 210, "ACCEPTED,\nainda sem crédito")
    msg(3, "B", "S", 152, "CreditResponse")
    nota_caixa(xs["S"], 108, "SETTLED: o valor vai\npara a reserva do Gavião", destaque=True)
    # 4: o SPI avisa os dois bancos (um tópico por banco)
    y4 = 54
    seta(ax, (xs["S"], y4), (xs["B"], y4))
    seta(ax, (xs["S"], y4), (xs["A"], y4))
    for x in (xs["A"], xs["B"]):
        ax.text((xs["S"] + x) / 2, y4 + 6, "SettlementNotice", fontproperties=F_MONO, fontsize=16, ha="center", va="bottom")
    numero_em(xs["S"], y4, 4)
    nota_caixa(xs["B"], 16, "credita Carla")
    nota_caixa(xs["A"], 16, "COMPLETED")
    salvar(fig, saida / "saga-hold")


# ---------------------------------------------------------------- saída

PNG_DIR: Path | None = None


def salvar(fig, base: Path):
    fig.savefig(base.with_suffix(".svg"), metadata={"Date": None})
    if PNG_DIR:
        fig.savefig(PNG_DIR / (base.name + ".png"), dpi=144)
    plt.close(fig)
    print("gravado:", base.with_suffix(".svg").relative_to(RAIZ))


def main():
    global PNG_DIR
    ap = argparse.ArgumentParser()
    ap.add_argument("--png", type=Path, help="pasta para PNGs de conferência")
    args = ap.parse_args()
    if args.png:
        PNG_DIR = args.png
        PNG_DIR.mkdir(parents=True, exist_ok=True)
    saida = AQUI
    g_c3_antes_depois(saida)
    g_c3_percentis(saida)
    g_caos(saida)
    g_canary(saida)
    g_rampa(saida)
    g_distribuido(saida)
    d_containers(saida)
    d_saga(saida)


if __name__ == "__main__":
    main()

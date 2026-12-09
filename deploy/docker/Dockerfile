# syntax=docker/dockerfile:1

# Imagem única do Urubu do Pix: contém todos os binários de cmd/* em /app/.
# Cada serviço do compose.yaml escolhe o seu com `entrypoint`.
#
#   docker build -f deploy/docker/Dockerfile -t urubu-do-pix:dev .

# ---------------------------------------------------------------------------
# Estágio de build
# ---------------------------------------------------------------------------
FROM golang:1.27.4-alpine AS builder

# Usa só o toolchain da imagem; nunca tenta baixar outro durante o build.
ENV GOTOOLCHAIN=local \
    GOFLAGS=-mod=readonly

WORKDIR /src

# Dependências primeiro: esta camada só é refeita quando go.mod/go.sum mudam.
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod \
    go mod download

# Código-fonte (o que não entra está no .dockerignore).
COPY . .

# CGO desligado gera binários estáticos, que rodam na imagem distroless.
# -trimpath e -s -w deixam os binários reprodutíveis e menores.
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    mkdir -p /out && \
    CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/ ./cmd/...

# ---------------------------------------------------------------------------
# Imagem final
# ---------------------------------------------------------------------------
FROM gcr.io/distroless/static-debian12:nonroot

WORKDIR /app
COPY --from=builder /out/ /app/

# Sem shell, sem root. Não há ENTRYPOINT fixo: o Compose define um por serviço
# (ex.: entrypoint: ["/app/psp"]). O único serviço que muda de usuário é o
# certgen, que escreve os certificados em /certs como root.
USER nonroot:nonroot

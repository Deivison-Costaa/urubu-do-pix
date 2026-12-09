# syntax=docker/dockerfile:1

# Imagem do gerador de carga do canary (tests/canary/loadgen). Só biblioteca
# padrão, binário estático, sem shell. O contexto de build é a RAIZ do repositório:
#
#   docker build -f tests/canary/loadgen/Dockerfile -t urubu-canary-loadgen:dev .
#   kind load docker-image urubu-canary-loadgen:dev --name urubu-canary

FROM golang:1.27.2-alpine AS builder

ENV GOTOOLCHAIN=local \
    GOFLAGS=-mod=readonly

WORKDIR /src
COPY go.mod go.sum ./
COPY tests/canary/loadgen ./tests/canary/loadgen

RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/loadgen ./tests/canary/loadgen

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=builder /out/loadgen /loadgen
USER nonroot:nonroot
ENTRYPOINT ["/loadgen"]

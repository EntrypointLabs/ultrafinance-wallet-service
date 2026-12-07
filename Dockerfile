# Builds the wallet service into a distroless image that runs as a non-root user; migrations are embedded in the binary.
# go.mod replaces the kit, routing and vendoring modules with sibling folders, so build from the folder holding all four:
#   docker build -f ultrafinance-wallet-service/Dockerfile -t ultrafinance-wallet-service .
# Run migrations with the same image: docker run ... ultrafinance-wallet-service migrate (as MIGRATE_POSTGRES_USER;
# the server logs in as POSTGRES_USER, a plain uf_app member). GO_VERSION follows go.mod; the other ARGs are for tests.

ARG GO_VERSION=1.27.4
ARG RUNTIME_IMAGE=gcr.io/distroless/static-debian12:nonroot

FROM golang:${GO_VERSION}-alpine AS build
ARG GOTOOLCHAIN=local
ENV GOTOOLCHAIN=${GOTOOLCHAIN} CGO_ENABLED=0 GOOS=linux
WORKDIR /src
COPY ultrafinance-kit/go.mod ultrafinance-kit/go.sum ./ultrafinance-kit/
COPY Ultrafinance-routing-service/go.mod Ultrafinance-routing-service/go.sum ./Ultrafinance-routing-service/
COPY ultrafinance-vendoring-service/go.mod ultrafinance-vendoring-service/go.sum ./ultrafinance-vendoring-service/
COPY ultrafinance-wallet-service/go.mod ultrafinance-wallet-service/go.sum ./ultrafinance-wallet-service/
WORKDIR /src/ultrafinance-wallet-service
RUN go mod download
COPY ultrafinance-kit /src/ultrafinance-kit
COPY Ultrafinance-routing-service /src/Ultrafinance-routing-service
COPY ultrafinance-vendoring-service /src/ultrafinance-vendoring-service
COPY ultrafinance-wallet-service /src/ultrafinance-wallet-service
RUN --mount=type=cache,target=/root/.cache/go-build go build -trimpath -ldflags="-s -w" -o /out/wallet ./cmd/wallet

FROM ${RUNTIME_IMAGE}
COPY --from=build /out/wallet /wallet
USER 65532:65532
EXPOSE 8082
ENTRYPOINT ["/wallet"]

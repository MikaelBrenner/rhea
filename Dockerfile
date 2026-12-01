ARG GO_IMAGE=golang:1.26-alpine

FROM ${GO_IMAGE} AS builder

RUN apk add --no-cache ca-certificates tzdata

WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download

COPY cmd ./cmd
COPY internal ./internal

ARG VERSION=dev
ARG COMMIT=none
ARG DATE=unknown

RUN CGO_ENABLED=0 GOOS=linux go build \
    -trimpath \
    -ldflags="-s -w -X github.com/MikaelBrenner/rhea/internal/version.Version=${VERSION} -X github.com/MikaelBrenner/rhea/internal/version.Commit=${COMMIT} -X github.com/MikaelBrenner/rhea/internal/version.Date=${DATE}" \
    -o /out/rhea \
    ./cmd/rhea

FROM scratch

COPY --from=builder /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=builder /usr/share/zoneinfo /usr/share/zoneinfo
COPY --from=builder /out/rhea /rhea

USER 65532:65532

EXPOSE 8080 9091

ENTRYPOINT ["/rhea"]
CMD ["-config", "/etc/rhea/rhea.toml"]

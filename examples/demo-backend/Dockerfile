ARG GO_IMAGE=golang:1.26-alpine

FROM ${GO_IMAGE} AS builder
WORKDIR /src
COPY examples/demo-backend/main.go .
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/demo-backend main.go

FROM scratch
COPY --from=builder /out/demo-backend /demo-backend
USER 65532:65532
EXPOSE 10200
ENTRYPOINT ["/demo-backend"]

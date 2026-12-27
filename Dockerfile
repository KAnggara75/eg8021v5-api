# syntax=docker/dockerfile:1

FROM golang:1.27-alpine AS builder
WORKDIR /src

COPY go.mod ./
COPY . .

RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/eg8021v5-api .

FROM gcr.io/distroless/static-debian12:nonroot
WORKDIR /app

COPY --from=builder /out/eg8021v5-api /app/eg8021v5-api

EXPOSE 8080
USER nonroot:nonroot
ENTRYPOINT ["/app/eg8021v5-api"]

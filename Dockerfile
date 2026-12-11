FROM golang:1.26-alpine AS builder

WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download

COPY . .
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/plugnmeet-oa-ext ./cmd/server

FROM alpine:3.21

RUN apk add --no-cache ca-certificates tzdata
WORKDIR /app
COPY --from=builder /out/plugnmeet-oa-ext /app/plugnmeet-oa-ext

EXPOSE 8090
ENTRYPOINT ["/app/plugnmeet-oa-ext", "-config", "/app/config.yaml"]

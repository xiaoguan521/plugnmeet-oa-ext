FROM --platform=$BUILDPLATFORM golang:1.26-alpine AS builder

ARG TARGETOS=linux
ARG TARGETARCH=amd64

WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download

COPY . .
RUN CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} go build -trimpath -ldflags="-s -w" -o /out/plugnmeet-oa-ext ./cmd/server

FROM alpine:3.21

RUN apk add --no-cache ca-certificates tzdata
WORKDIR /app
COPY --from=builder /out/plugnmeet-oa-ext /app/plugnmeet-oa-ext

EXPOSE 8090
ENTRYPOINT ["/app/plugnmeet-oa-ext", "-config", "/app/config.yaml"]

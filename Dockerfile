FROM node:22-alpine AS web-builder
WORKDIR /src/web
COPY web/package.json web/package-lock.json ./
RUN npm ci
COPY web/ ./
RUN npm run build

FROM golang:1.26-alpine AS go-builder
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd/ ./cmd/
COPY internal/ ./internal/
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/server ./cmd/server

FROM alpine:3.21
RUN apk add --no-cache ca-certificates tzdata wget \
    && adduser -D -u 10001 app
WORKDIR /app
COPY --from=go-builder /out/server /app/server
COPY --from=web-builder /src/web/dist /app/web/dist
COPY migrations/ /app/migrations/
COPY openapi.yaml /app/openapi.yaml
USER app
EXPOSE 8080
ENTRYPOINT ["/app/server"]

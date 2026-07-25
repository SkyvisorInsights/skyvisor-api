# syntax=docker/dockerfile:1.7

FROM golang:1.26.5-alpine AS build
WORKDIR /src
RUN apk add --no-cache ca-certificates git
COPY go.mod go.sum ./
RUN --mount=type=secret,id=git_token,required=true \
    git config --global url."https://x-access-token:$(cat /run/secrets/git_token)@github.com/".insteadOf "https://github.com/" \
    && GOPRIVATE=github.com/SkyvisorInsights/* go mod download \
    && git config --global --unset-all url."https://x-access-token:$(cat /run/secrets/git_token)@github.com/".insteadOf
COPY . .
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/skyvisor-api ./cmd/api
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/skyvisor-migrate ./cmd/migrate

FROM alpine:3.22
RUN apk add --no-cache ca-certificates tzdata && addgroup -S skyvisor && adduser -S -G skyvisor skyvisor
COPY --from=build /out/skyvisor-api /usr/local/bin/skyvisor-api
COPY --from=build /out/skyvisor-migrate /usr/local/bin/skyvisor-migrate
ENV ADDR=0.0.0.0:8080
USER skyvisor
EXPOSE 8080
ENTRYPOINT ["/usr/local/bin/skyvisor-api"]

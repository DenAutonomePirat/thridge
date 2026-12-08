FROM golang:1.22-alpine AS build

WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download

COPY *.go ./
RUN mkdir -p /out && CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/thridge .

FROM alpine:3.21

RUN apk add --no-cache ca-certificates \
    && addgroup -S app \
    && adduser -S -G app app \
    && mkdir -p /var/lib/thridge \
    && chown app:app /var/lib/thridge

COPY --from=build /out/thridge /usr/local/bin/thridge

ENV STATE_FILE=/var/lib/thridge/bridge-state.json
VOLUME ["/var/lib/thridge"]
USER app
ENTRYPOINT ["/usr/local/bin/thridge"]

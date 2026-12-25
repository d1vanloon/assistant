FROM golang:1.26-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY *.go ./
COPY web/ web/
RUN --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 go test -trimpath ./... && CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /hearth . \
    && mkdir /data && chown 10001:10001 /data

FROM alpine:3.23
RUN apk add --no-cache ca-certificates espeak-ng ffmpeg
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/
COPY --from=build --chown=10001:10001 /data /data
COPY --from=build /hearth /hearth
USER 10001:10001
ENV HEARTH_LISTEN=:8080 HEARTH_DATA=/data
EXPOSE 8080
ENTRYPOINT ["/hearth"]

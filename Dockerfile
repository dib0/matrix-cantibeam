# Builds the bridge and puts it in a small image. Everything the bridge keeps is in /data.
FROM golang:1.27-alpine AS build
# The SQLite driver is C, so the build needs a C compiler. The Matrix encryption is pure Go (goolm).
RUN apk add --no-cache build-base git
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG TAG=unknown
ARG COMMIT=unknown
RUN CGO_ENABLED=1 go build -tags goolm -trimpath \
    -ldflags "-s -w -X main.Tag=$TAG -X main.Commit=$COMMIT -X 'main.BuildTime=$(date -Iseconds)'" \
    -o /out/matrix-cantibeam ./cmd/matrix-cantibeam

FROM alpine:3
RUN apk add --no-cache ca-certificates su-exec tzdata
COPY --from=build /out/matrix-cantibeam /usr/bin/matrix-cantibeam
COPY docker-run.sh /docker-run.sh
RUN chmod +x /docker-run.sh
VOLUME /data
WORKDIR /data
# The port the Matrix server calls the bridge on (appservice.port in the config).
EXPOSE 29345
CMD ["/docker-run.sh"]

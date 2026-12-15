# Debian rather than Alpine: the SQL parser needs cgo and glibc.
FROM golang:1.26-bookworm AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN go build -o /out/ ./cmd/interleave ./demo/buggyshop/cmd/buggyshop

FROM debian:bookworm-slim AS interleave
COPY --from=build /out/interleave /usr/local/bin/
ENTRYPOINT ["interleave"]

FROM debian:bookworm-slim AS buggyshop
COPY --from=build /out/buggyshop /usr/local/bin/
ENTRYPOINT ["buggyshop"]

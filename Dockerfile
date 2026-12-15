# Debian rather than Alpine: the SQL parser needs cgo and glibc.
FROM golang:1.26-bookworm AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG VERSION
RUN go build -trimpath -ldflags="-s -w -X main.version=$VERSION" -o /out/ ./cmd/interleave ./demo/buggyshop/cmd/buggyshop ./demo/buggyshop/cmd/loadgen

FROM debian:bookworm-slim AS buggyshop
COPY --from=build /out/buggyshop /out/loadgen /usr/local/bin/
USER nobody
CMD ["buggyshop"]

# The default target: the tool itself.
FROM debian:bookworm-slim AS interleave
COPY --from=build /out/interleave /usr/local/bin/
RUN useradd --uid 10001 interleave && install -d -o interleave /data
USER interleave
WORKDIR /data
ENTRYPOINT ["interleave"]

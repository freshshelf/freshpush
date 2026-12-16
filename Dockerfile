FROM golang:1.26-bookworm AS build
WORKDIR /build
ENV CGO_ENABLED=0
COPY go.mod go.sum ./
RUN go mod download && go mod verify
COPY . .
RUN go test -mod=readonly ./... && \
    go build -mod=readonly -trimpath -ldflags="-s -w" -o /out/freshpush .

FROM scratch
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=build /out/freshpush /freshpush
USER 10001:10001
ENTRYPOINT ["/freshpush"]

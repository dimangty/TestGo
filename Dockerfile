FROM golang:1.26.0-alpine3.23 AS toolchain
ENV CGO_ENABLED=0 GOTOOLCHAIN=local

FROM toolchain AS migrate-build
RUN GOBIN=/out go install -trimpath -tags postgres github.com/golang-migrate/migrate/v4/cmd/migrate@v4.19.1

FROM scratch AS migrator
COPY --from=toolchain /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/
COPY --from=migrate-build /out/migrate /migrate
USER 65532:65532
ENTRYPOINT ["/migrate"]

FROM toolchain AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN go build -mod=readonly -trimpath -o /out/myposts ./cmd/gateway

FROM scratch AS backend
COPY --from=toolchain /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/
COPY --from=build /out/myposts /myposts
USER 65532:65532
EXPOSE 8080
ENTRYPOINT ["/myposts"]

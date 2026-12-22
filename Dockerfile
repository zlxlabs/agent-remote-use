FROM golang:1.25 AS build

WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd/ cmd/
COPY gateway/ gateway/
COPY node/ node/
COPY client/ client/
COPY adapter/ adapter/
COPY internal/ internal/
COPY lease/ lease/
COPY proto/ proto/
ARG VERSION=dev
RUN CGO_ENABLED=0 go build -trimpath -buildvcs=false -ldflags="-s -w -X main.version=${VERSION}" -o /out/aru ./cmd/aru

FROM scratch
COPY --from=build /out/aru /aru
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
USER 65532:65532
ENTRYPOINT ["/aru"]

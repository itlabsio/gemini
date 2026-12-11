FROM golang:1.27.5-alpine AS build
ARG TARGETOS
ARG TARGETARCH
WORKDIR /src
RUN apk update && \
    apk upgrade && \
    apk add ca-certificates && \
    update-ca-certificates
COPY go.* ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY . .
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags="-s -w" -o /out/gemini ./cmd/gemini

# Финальный образ несёт и API-сервер, и dump/restore-раннер, поэтому нужны
# клиентские утилиты PostgreSQL (подкоманды `gemini dump` / `gemini restore`).
# pg_dump -Fc жмёт сам (zlib в бинаре), отдельный gzip не нужен.
#
# Несколько мажоров клиента (postgresql<N>-client, бинари в
# /usr/libexec/postgresql<N>/): архив pg_dump -Fc несёт формат своей мажорной
# версии и список GUC, которые pg_restore выставляет на целевом сервере. Дамп
# снимаем pg_dump'ом мажора источника, restore — pg_restore'ом мажора архива
# (см. backend/internal/jobrunner/pgclient.go). Набор мажоров держать синхронно
# с alpine. Минор закреплён: в 3.25 postgresql16-client уже нет, а без него
# дамп сервера PG16 снимался бы pg_dump 17 и не восстанавливался бы в PG16.
# Поднимать минор — только вместе с решением, как жить без старшего из мажоров.
FROM alpine:3.24 AS final
# Внешние CA в системный trust store — с пиннингом хэша: подмена файла в бакете
# не должна давать доверенный корень. Обновили CA у провайдера — пересчитать sha256.
ADD --checksum=sha256:6d148f85b5213445b23ad22ff45e47e1aa2be968f183f9bd6ff39de54d47a8ef "https://storage.yandexcloud.net/cloud-certs/CA.pem" /usr/local/share/ca-certificates/YandexCA.crt
ADD --checksum=sha256:7836723bfea3db2ebe418779f60f1ddd8ed6a50e904c9ba67b7db13a2a417ce7 "https://storage.dbaas.selcloud.ru/CA.pem" /usr/local/share/ca-certificates/SelectelDBaaSCA.crt
ADD --checksum=sha256:abc6c2df00dc7a6cc48df3f794a19b00afdf74024e3fa343eae4ebd9fafbd08d "https://storage.yandexcloud.net/itlabs-ca/devops/root.crt" /usr/local/share/ca-certificates/itlabs-devops-root.crt
RUN apk update && \
    apk upgrade && \
    apk add ca-certificates postgresql16-client postgresql17-client postgresql18-client tzdata && \
    update-ca-certificates && \
    addgroup -g 10001 -S gemini && adduser -u 10001 -S -G gemini gemini
COPY --from=build /out/gemini /usr/local/bin/gemini
USER 10001:10001
EXPOSE 8080
ENTRYPOINT ["gemini"]
CMD ["serve"]

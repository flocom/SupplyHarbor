# syntax=docker/dockerfile:1
# Image pour serveur ARM 64 bits uniquement (linux/arm64).
FROM golang:1.27.5-alpine@sha256:8a75a689dd0c842764e6df05ff6d8a06fd2c2824f3668352f747bef28e6b39fa AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags="-s -w" -o /out/supplyharbor ./cmd/supplyharbor && mkdir /out/data

FROM cloudflare/cloudflared:2026.12.2@sha256:1984c699f48667554b8249e4f4953bf3d217ec20a9f6974a3770fb79712087e4 AS cloudflared

FROM gcr.io/distroless/static-debian13:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5
COPY --from=cloudflared /usr/local/bin/cloudflared /usr/local/bin/cloudflared
COPY --from=build /out/supplyharbor /usr/local/bin/supplyharbor
# Un volume neuf reprend ce propriétaire : aucune commande de permissions n'est nécessaire.
COPY --from=build --chown=65532:65532 --chmod=700 /out/data /data
USER 65532:65532
VOLUME /data
EXPOSE 8787
ENTRYPOINT ["supplyharbor"]
CMD ["serveur"]

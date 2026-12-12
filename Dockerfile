# Not built on the development machine (no Docker there). See KNOWN-ISSUES #1.
FROM golang:1.27 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/api ./cmd/api \
 && CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/worker ./cmd/worker \
 && CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/migrate ./cmd/migrate

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/ /app/
# The image is for hosting: production by default, so a service started without its settings stops
# with the list of what is missing instead of trying the embedded development database. The API
# listens on the PORT the host gives (Render: 10000), else 8080. Attachments go to a writable folder.
ENV ERP_ENV=production \
    ERP_FILES_DIR=/tmp/erp-files
USER nonroot
EXPOSE 8080
ENTRYPOINT ["/app/api"]

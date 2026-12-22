FROM golang:1.26 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o /prtab ./cmd/prtab

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /prtab /prtab
VOLUME /data
EXPOSE 4317 4318
ENTRYPOINT ["/prtab"]
CMD ["serve", "--db", "/data/prtab.db"]

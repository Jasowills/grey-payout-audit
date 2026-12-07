FROM golang:1.22-alpine
WORKDIR /app
COPY go.mod ./
COPY main.go ./
RUN go build -o mock-provider main.go
EXPOSE 4005
CMD ["./mock-provider"]

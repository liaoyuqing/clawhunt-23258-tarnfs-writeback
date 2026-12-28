# Build with context = environment/:  docker build -t tarnfs-task environment/
FROM golang:1.24-bookworm

WORKDIR /app
COPY . /app

ENV GOTOOLCHAIN=local
RUN go build ./... && go vet ./...

CMD ["/bin/bash"]

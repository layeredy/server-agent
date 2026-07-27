BINARY := layeredy-server-agent

.PHONY: build clean

build:
	go build -o $(BINARY) .

clean:
	rm -f $(BINARY)

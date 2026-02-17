.PHONY: build run clean pi

build:
	go build -o picron .

run: build
	./picron

# Cross-compile for Raspberry Pi Zero W (ARMv6)
pi:
	GOOS=linux GOARCH=arm GOARM=6 go build -ldflags="-s -w" -o picron-arm .

clean:
	rm -f picron picron-arm

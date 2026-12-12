.PHONY: build package vet test icon clean

TMP_BASE := $(patsubst %/,%,$(or $(TMPDIR),/tmp))
DIST_DIR ?= $(TMP_BASE)/project-builds/scoutdeck/dist

build:
	python3 scripts/build.py --out "$(DIST_DIR)"

package:
	python3 scripts/package.py --out "$(DIST_DIR)"

vet:
	go vet ./...
	go vet -tags live ./...

test:
	go test -race ./...
	go test -C third_party/goroslib -race -run '^TestScout' .

icon:
	@tmp=$$(mktemp -d) && \
	swift scripts/make_icon.swift assets/icon-1024.png && \
	mkdir -p "$$tmp/ScoutDeck.iconset" && \
	for s in 16 32 128 256 512; do \
		sips -z $$s $$s assets/icon-1024.png --out "$$tmp/ScoutDeck.iconset/icon_$${s}x$${s}.png" >/dev/null && \
		s2=$$((s * 2)) && \
		sips -z $$s2 $$s2 assets/icon-1024.png --out "$$tmp/ScoutDeck.iconset/icon_$${s}x$${s}@2x.png" >/dev/null; \
	done && \
	iconutil -c icns "$$tmp/ScoutDeck.iconset" -o assets/ScoutDeck.icns && \
	rm -rf "$$tmp"

clean:
	rm -rf dist "$(DIST_DIR)"

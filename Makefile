.PHONY: build install

INSTALL_DIR ?= $(HOME)/.local/bin

build:
	@echo "Building goliath-cli in Docker..."
	@mkdir -p dist
	docker build --target cli --output type=local,dest=./dist .

install:
	@echo "Installing goliath-cli to $(INSTALL_DIR)..."
	@test -f dist/goliath-cli || (echo "Error: dist/goliath-cli not found. Run 'make build' first." && exit 1)
	@mkdir -p "$(INSTALL_DIR)"
	install -m 755 dist/goliath-cli "$(INSTALL_DIR)/goliath-cli"

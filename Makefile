.PHONY: setup lint test check-secrets clean

PYTHON := .venv/bin/python
PYTEST := .venv/bin/pytest
RUFF := .venv/bin/ruff
PRE_COMMIT := .venv/bin/pre-commit

setup:
	python3 -m venv .venv
	$(PYTHON) -m pip install --upgrade pip
	$(PYTHON) -m pip install -e "./assistant[dev]"
	$(PRE_COMMIT) install

lint:
	cd gateway && go vet ./...
	$(RUFF) check assistant

test:
	cd gateway && go test -v ./...
	$(PYTEST) -v assistant/tests

check-secrets:
	$(PRE_COMMIT) run --all-files

clean:
	rm -rf .pytest_cache .ruff_cache gateway/bin

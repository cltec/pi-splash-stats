FROM node:22-bookworm

WORKDIR /workspace
COPY scripts/quality.json scripts/quality.json
ARG PI_VERSION
RUN set -eu; \
    version="$(node -e 'const version = process.env.PI_VERSION ?? require("./scripts/quality.json").piVersion; if (!/^[0-9]+\.[0-9]+\.[0-9]+$/.test(version)) throw new Error("Expected an exact stable Pi version"); process.stdout.write(version)')"; \
    npm install --prefix /opt/pi --ignore-scripts --no-audit --no-fund \
      "@earendil-works/pi-coding-agent@$version"; \
    test -x /opt/pi/node_modules/.bin/pi

ENV PI_BIN=/opt/pi/node_modules/.bin/pi

COPY package.json README.md LICENSE CHANGELOG.md ./
COPY src/ src/
COPY e2e/harness.ts e2e/smoke.ts e2e/
COPY scripts/check-package.mjs scripts/isolation.mjs scripts/

CMD ["npm", "run", "test:e2e"]

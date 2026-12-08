FROM node:22.19-alpine

RUN apk add --no-cache postgresql16-client

WORKDIR /app
COPY package.json package-lock.json ./
RUN npm ci

COPY --chown=node:node server ./server
COPY --chown=node:node scripts ./scripts
COPY --chown=node:node web ./web
RUN npm run web:build:prod

USER node
EXPOSE 8899

CMD ["node", "--import", "tsx", "scripts/workbench-start.ts"]

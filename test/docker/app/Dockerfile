FROM node:22-alpine
ARG VERSION
ARG BROKEN=0
ENV VERSION=$VERSION BROKEN=$BROKEN
COPY server.js /server.js
CMD ["node", "/server.js"]

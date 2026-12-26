FROM pgvector/pgvector:pg16
ARG VERSION
ARG FAILS=false
ENV VERSION=$VERSION FAILS=$FAILS
CMD ["sh", "-c", "if $FAILS; then echo 'column already exists'; exit 1; fi; psql \"$DATABASE_URL\" -v ON_ERROR_STOP=1 -qc \"CREATE TABLE IF NOT EXISTS migrations(version text); INSERT INTO migrations VALUES ('$VERSION')\" && echo migrated to $VERSION"]

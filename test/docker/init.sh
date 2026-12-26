#!/bin/sh
psql -v ON_ERROR_STOP=1 -U shop -d shop -c "CREATE ROLE shop_app LOGIN PASSWORD 'first'"

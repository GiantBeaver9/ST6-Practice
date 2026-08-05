#!/bin/bash
# Creates the two independent databases on first Postgres init. Each service
# dials its own database with its own connection pool (the two-DB / isolated-pool
# decision: the delivery firehose can never exhaust the pool serving the UI).
set -e
psql -v ON_ERROR_STOP=1 --username "$POSTGRES_USER" <<-EOSQL
    CREATE DATABASE webhook_customers;
    CREATE DATABASE webhook_events;
EOSQL
echo "init-dbs: created webhook_customers and webhook_events"

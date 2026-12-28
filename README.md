# migrate

Brings an application's PostgreSQL database up to date with its SQL files. It
runs, applies what is new, and ends. [goose](https://github.com/pressly/goose)
does the applying. This adds what goose's own command doesn't do:

- **One run at a time.** Two started together apply each file once.
- **Only as the owner of the database.** Tables belong to whoever creates them,
  so any other role is refused, a superuser included.
- **Never past an edited file.** A file that changed after it was applied stops
  the run before anything is applied.
- **Only to a server it can verify.** Its certificate has to match its name,
  unless the server is on the same machine.

A pull request that changes an application's files is checked by the
[action](#in-a-pull-request) in this repository.

## In an application's image

```dockerfile
COPY --from=ghcr.io/rmypg/migrate:v0.1.0@sha256:… /migrate /migrate
COPY migrations /migrations
```

Run `/migrate` with `DATABASE_URL` set, before the new version starts:

```
postgres://OWNER:PASSWORD@HOST/DATABASE?sslmode=verify-full&sslrootcert=/path/ca.crt
```

It ends with 0 when the database has every file, and with 1 and the reason
otherwise. `-help` lists the options. An address that isn't accepted is never
printed, nor is its password.

A statement that waits 5 seconds for a lock gives up (`-lock-timeout`). While it
waits, everyone who comes after it waits too, so without a limit one long query
and one migration can stop an application. Its file is rolled back, and it is
safe to run again. A statement may run for 5 minutes (`-statement-timeout`). A
file that needs longer can say `SET LOCAL statement_timeout = '30min';`.

An older image leaves a newer database alone. It applies nothing and ends with 0.

## Files

`0001_first_tables.sql`, `0002_…`: four digits with no gap and none twice, then
lower-case letters, digits and `_`.

```sql
-- +goose Up
CREATE TABLE note(
  id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  body text NOT NULL
);
```

- Each file runs in a transaction of its own, together with the record that it
  was applied. A file that fails leaves nothing.
- A file that has been released never changes. Write a new one.
- `+goose Down` is refused. To take something back, write a new file.
- `+goose ENVSUB` is refused, since the same file could then do different things.
- A function's body goes between `-- +goose StatementBegin` and
  `-- +goose StatementEnd`, since goose otherwise ends a statement at each `;`.

An index on a table in use is built outside a transaction, in a file with
nothing else in it. Such a file isn't rolled back: if it stops halfway, what it
did stays, and it runs again. So it first removes what the last attempt left:

```sql
-- squawk-disable-assume-in-transaction
-- +goose NO TRANSACTION
-- +goose Up
SET statement_timeout = '30min';
-- squawk-ignore ban-drop-index
DROP INDEX CONCURRENTLY IF EXISTS note_body;
-- squawk-ignore prefer-robust-stmts
CREATE INDEX CONCURRENTLY note_body ON note(body);
RESET statement_timeout;
```

`SET LOCAL` does nothing in such a file, hence the plain `SET`. `RESET` takes it
back, since the files after it use the same connection.

## In a pull request

```yaml
on: pull_request
jobs:
  migrations:
    runs-on: ubuntu-24.04
    permissions:
      contents: read
    steps:
      - uses: actions/checkout@… # a full commit
        with:
          fetch-depth: 2
          persist-credentials: false
      - uses: RMYPG/migrate@… # a full commit
        with:
          directory: migrations
          owner: app_owner
          roles: app_server
```

It compares the pull request with the branch it goes to:

1. No released file was changed, renamed or deleted.
2. The new files follow the [SQL rules](#sql-rules).
3. The released files run on an empty PostgreSQL 18, and then the new ones, as
   the owner and with the same limits. `roles` are the other roles the files
   name. A role missing from the list fails here, not on the real database.

It sees the branch as it was when the check ran. Require branches to be up to
date before merging, or two pull requests can bring the same number.

The same check runs by hand, on commits:

```sh
mise exec -- ./check.sh ../application migrations origin/main app_owner app_server
```

## SQL rules

[squawk](https://squawkhq.com) refuses what stops or breaks the version of the
application that is still running, such as dropping a column. To do it on
purpose, write above the statement why it is safe now, and then:

```sql
-- squawk-ignore ban-drop-column
```

[squawk.toml](squawk.toml) has the settings. squawk doesn't notice a `DELETE` or
`UPDATE` without `WHERE`, a `GRANT` to `PUBLIC`, or a `SECURITY DEFINER`
function. A reviewer has to look for those.

## The history

goose keeps its own table, `goose_db_version`, as its command does, so that
command can go on with the same database. Beside it, `migration_digest` has the
SHA-256 of each file as it was applied. A file that something else applied has no
digest. It is accepted, and named in the output.

## Work on it

`mise install`, then `mise run ci`. The tests start their own PostgreSQL, without
Docker. A tag `vX.Y.Z` on `main` publishes `ghcr.io/rmypg/migrate:vX.Y.Z`.

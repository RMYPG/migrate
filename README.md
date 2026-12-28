# migrate

Brings an application's PostgreSQL database up to date with its SQL files. It
runs, applies what is new, and ends. [goose](https://github.com/pressly/goose)
does the applying. This adds what goose's own command doesn't do:

- **One run at a time.** Two started together apply each file once.
- **Only as the owner of the database.** Tables belong to whoever creates them,
  so any other role is refused, a superuser included.
- **Never past an edited file.** A file that changed after it was applied stops
  the run before anything is applied.
- **Each file whole or not at all.** A file that ends its own transaction is
  refused.
- **Only to a server it can verify.** Its certificate has to match its name,
  unless the server is on the same machine.

A pull request that changes an application's files is checked by the
[action](#in-a-pull-request) in this repository.

## In an application's image

Every application has the command and its SQL files in
its own image, so that they always match its server. The command is one file that
needs nothing else, Go included.

**In any language,** copy it from this repository's image:

```dockerfile
COPY --from=ghcr.io/rmypg/migrate:v0.2.1@sha256:… /migrate /migrate
COPY migrations /migrations
```

The image is for `linux/amd64`. `docker buildx imagetools inspect
ghcr.io/rmypg/migrate:v0.2.1` prints its digest.

The application's tests run the same command to bring their database up to date.
The database has to be on `localhost`, since any other address needs a verified
certificate:

```sh
docker run --rm --network host -v "$PWD/migrations:/migrations:ro" -e DATABASE_URL ghcr.io/rmypg/migrate:v0.2.1
```

**In Go,** the module takes the place of that image, so that `go.mod` names one
version for the command and for the tests, which call `migrate.Up`:

```sh
go get -tool github.com/RMYPG/migrate/cmd/migrate@v0.2.1
```

```dockerfile
# In the stage that builds the server, after go mod download:
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /migrate github.com/RMYPG/migrate/cmd/migrate

# In the image:
COPY --from=build /migrate /migrate
COPY migrations /migrations
```

Run `/migrate` with `DATABASE_URL` set, before the new version starts:

```
postgres://OWNER:PASSWORD@HOST/DATABASE?sslmode=verify-full&sslrootcert=/path/ca.crt
```

It ends with 0 when the database has every file, and with 1 and the reason
otherwise. `-help` lists the options. A character in the password that means
something in a URL, such as `/`, `@`, `?` or `#`, has to be percent-encoded. An
address with one that isn't is refused, and no error shows the password.

A statement that waits 5 seconds for a lock gives up (`-lock-timeout`). While it
waits, everyone who comes after it waits too, so without a limit one long query
and one migration can stop an application. Its file is rolled back, and it is
safe to run again. An application that has to answer sooner sets less.

A statement may run for 5 minutes (`-statement-timeout`). A file that needs longer
can say `SET LOCAL statement_timeout = '10min';`, if whatever runs the command
gives it that long.

A run that is stopped, by SIGTERM as Kubernetes does or by Ctrl-C, tells
PostgreSQL to cancel the statement that is running. It ends with 1 once
PostgreSQL has let go of its locks, which usually takes less than a second. The
file is rolled back, unless PostgreSQL was already committing it. Either way it is
safe to run again.

If PostgreSQL doesn't answer, the run ends all the same, after 20 seconds at most.
The locks can then stay until `-statement-timeout`, or, if the network is gone,
until PostgreSQL notices that, which can take longer. So give the run at least the
30 seconds that Kubernetes gives by default (`terminationGracePeriodSeconds`): a
run that is killed cancels nothing.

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
  was applied. A file that fails leaves nothing. So a file with a `COMMIT` or
  `ROLLBACK`, or with `+goose NO TRANSACTION`, is refused. An `END` of a
  transaction is noticed only after the file ran, so what it did stays. The check
  of the pull request finds that first.
- `SET LOCAL`, and not `SET`: that would also hold for the files after it in the
  same run, and not for those of a later one.
- A file that has been released never changes. Write a new one, or see
  [when a released file is wrong](#when-a-released-file-is-wrong).
- `+goose Down` is refused. To take something back, write a new file.
- `+goose ENVSUB` is refused, since the same file could then do different things.
- A function's body goes between `-- +goose StatementBegin` and
  `-- +goose StatementEnd`, since goose otherwise ends a statement at each `;`.

Files belong in the directory itself. One in a directory below it is not read. A
`.go` file beside them is refused, so an `embed.go` goes elsewhere.

`CREATE INDEX CONCURRENTLY` can't run in a transaction, so it can't run here. An
index blocks writes to its table while it is built, which is short on a small one:

```sql
-- +goose Up
-- The table has few rows, so blocking writes is short.
-- squawk-ignore require-concurrent-index-creation, prefer-robust-stmts
CREATE INDEX note_body ON note(body);
```

### When a released file is wrong

**It fails on a real database,** on rows that no test had. A later file can't
repair that, since the run stops at this one. First find out which databases have
applied it. Each answers `SELECT version_id FROM goose_db_version`.

- **None has:** correct the file, in a pull request that does nothing else. The
  check refuses it, as it should. Whoever answers for the databases merges it all
  the same. From then on the corrected file is the released one.
- **One has:** the file stays as it is. In the database where it fails, change the
  rows that stop it, as a change that is reviewed by itself, and run it again.

**It was applied and did the wrong thing:** write a new file that corrects it. If
rows are lost, that takes a restored copy of the database.

## In a pull request

```yaml
on:
  pull_request:
    # And when it is pointed at another branch, which "edited" says.
    types: [opened, synchronize, reopened, edited]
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

That database has no rows but those the files write. A file that changes rows
needs a test of the application's own, with rows like the real ones.

**What it can't see.** A pull request brings its own workflow, so one that changes
this job, its `directory`, or where the files are, chooses what is checked. A
reviewer has to look at those. The command checks every applied file again before
it applies anything.

Give it a job of its own, as above: it needs a fresh checkout, and leaves its own
tools behind.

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
digest, and then the run is refused, since nothing says what was applied. Whoever
has made sure of it adds the row: the number, and what `sha256sum` prints.

## Work on it

`mise install`, then `mise run ci`. The tests start their own PostgreSQL, without
Docker. A release is a tag `vX.Y.Z` on `main`, which publishes
`ghcr.io/rmypg/migrate:vX.Y.Z`. Applications name the action by the tag's full
commit.

# Conformance cases

`cases/` is a copy of the shared conformance suite for Runway client libraries. The source of truth is [`conformance/cases`](https://github.com/runway-db/runway/tree/master/conformance) in the Runway repository, whose README documents the `case.json` format and how to write cases. The Rust client runs the same files.

Don't edit `cases/` here. To add or change a case, do it in the Runway repository, then copy it over:

```sh
mise run conformance:sync    # copy ../runway/conformance/cases into testdata/cases (RUNWAY_REPO overrides ../runway)
mise run conformance:check   # fail if the copy has drifted
mise run test                # run every case on SQLite and Postgres
```

The copy is committed, so `go test` needs neither the Runway repository nor its CLI.

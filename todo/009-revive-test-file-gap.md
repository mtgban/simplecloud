# 009 — `revive ./...` applies type-checked rules nondeterministically

**Status:** cause found; upstream bug, not yet reported. Worked around here
with a stable two-pass form; CI still runs the unstable one.

## Symptom

`revive ./...` sometimes reports an `unhandled-error` finding and sometimes
does not, on the same tree, the same pinned revive and the same machine.
This first showed up as a green local run and a red CI on an otherwise-clean
PR, and was taken for a local-versus-CI difference. It is not: CI is just as
likely to miss a finding, so a green lint job does not show the tree is clean.

Measured with revive v1.17.1 under go1.26.11, twenty runs each, with one
unchecked `json.Encoder.Encode` added to the tree:

| Finding in | `./...` reports it | `*.go` reports it |
|---|---|---|
| `package simplecloud`, a non-test file | 17 of 20 | — |
| `package simplecloud`, a test file | 16 of 20 | — |
| `package simplecloud_test` | 6 to 8 of 20 | 20 of 20 |

Earlier pins are no better: one run each of v1.13.0 through v1.17.0 caught
the external-test finding once in six.

## Cause

revive puts every file in a directory into one `lint.Package`, whose files are
a map. `Package.TypeCheck` (`lint/package.go`) type-checks them all under the
package name of whichever file the map yields first:

```go
for _, f := range p.files {
    anyFile = f
    ...
}
typesPkg, err := check(config, anyFile.AST.Name.Name, p.fset, astFiles, info)
```

When a directory holds both `simplecloud` and its external test package
`simplecloud_test`, the files of whichever package was not picked fail to
type-check, and the error is discarded (`Error: func(error) {}`). Rules that
need type information, such as `unhandled-error`, then see nothing for those
files. Syntactic rules are unaffected, which is why `var-naming` always fires.

The hit rates follow the file counts: with 10 of 14 files in `simplecloud`, an
in-package finding survives about 80% of runs; with 5 of 14 in
`simplecloud_test`, about 35%. A module holding one package catches the same
finding 30 times in 30; adding two external test files drops it to 23 in 30.

`revive … *.go` passes each file on its own, so there is no second package to
lose and the result is stable. It cannot see the package doc comment, though,
so it reports `should have a package comment` on every file.

## Current workaround

Run revive twice, so that each pass sees only one package clause: first
`./...` with every external test file passed to `-exclude`, then those files
on their own. AGENTS.md gives the commands. Measured as above, with one
unchecked `Encode` in each package, twenty runs:

| Finding in | `./...` reports it | two passes report it |
|---|---|---|
| `package simplecloud` | 15 of 20 | 20 of 20 |
| `package simplecloud_test` | 5 of 20 | 20 of 20 |

The second pass gets the package comment check right too: external test
files are exempt from it, so neither pass prints the noise `*.go` does.
`.revive.toml` also exempts `io.WriteString`, which is what surfaced the
first time.

## What would fix it

- **Upstream:** type-check a directory's files per package name. Worth
  reporting to mgechev/revive with the reproduction above.
- **Here and across the org:** the lint step uses the same `./...` form in
  every mtgban repository from `go-repository-template`, so a CI change
  belongs there: replace it with the two passes above, finding the external
  test files with a recursive `grep` in repositories with more than one
  directory. `-exclude` matches paths without a leading `./`.

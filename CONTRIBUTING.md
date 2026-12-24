# Contributing to MCPTRACKER

Thanks for helping. Bug reports, fixes, documentation and ideas are all welcome. By taking part you agree to follow the
[Code of Conduct](CODE_OF_CONDUCT.md).

## Report a problem or suggest something

* **Bug or feature:** [open an issue](https://github.com/Mahamudul8611/MCPtracker/issues/new/choose) and fill in the form. Check the
  [Troubleshooting](README.md#troubleshooting) section and existing issues first.
* **Security problem:** do not open a public issue. Follow [SECURITY.md](SECURITY.md).
* **Accessibility barrier:** see [ACCESSIBILITY.md](ACCESSIBILITY.md).

Never post access tokens, API keys, your `.env` file or `mcptracker.token`. Remove them from logs and screenshots.

## Set up

You need [Go](https://go.dev/dl) 1.27.4 or newer (see `go.mod`). No C compiler is needed.

```bash
git clone https://github.com/Mahamudul8611/MCPtracker.git
cd MCPtracker
HOST=127.0.0.1 go run .
```

Then open http://localhost:3000. `HOST=127.0.0.1` keeps the server on your own computer, so no token is needed.
In Windows PowerShell, run `$env:HOST="127.0.0.1"; go run .` instead.

The dashboard is the single file `web/index.html`, which is built into the binary. Restart the server to see changes to
it. The README lists [what each file does](README.md#repository-structure).

## Make a change

1. For anything large, open an issue first so we can agree on the approach.
2. Fork the repository and create a branch from `main`.
3. Keep each pull request to one subject.
4. Add or update a test when you change how the Go code behaves.
5. Update the README or `docs/` when users will notice the change.
6. Run the checks:

   ```bash
   gofmt -l .        # should not list a file you changed
   go vet ./...
   go test ./...
   ```

7. Open a pull request and fill in the template.

Do not commit rebuilt `mcptracker-*` binaries. The maintainer rebuilds them for each release.

## Project rules

* **Approval stays in place.** Nothing may run a command, change a file or let another agent reach the host without
  going through the existing policy and approval steps.
* **The dashboard works offline.** Do not load scripts, fonts or styles from other sites.
* **It stays a single binary** that builds with `CGO_ENABLED=0` for every platform in `build.sh`.
* **The dashboard stays accessible.** Give controls a name, and make them work with a keyboard.

## License

Contributions are released under the [MIT License](LICENSE).

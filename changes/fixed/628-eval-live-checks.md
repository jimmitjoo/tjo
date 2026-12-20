- **Evals: the comparative eval no longer decides two checks itself
  (#628)**: each hidden check now gets a server, a SQLite database and a fake
  Stripe of its own, so an app's login limit, which counted every earlier
  check's fixture logins from 127.0.0.1, can no longer fail
  `saas-teams/csrf-on-post`. For `idempotent-api`, whose prompt asks for
  `./app migrate up` as a command, the harness runs it on each live database
  before the server starts. An app that migrates only on that command, as
  tjo's convention has it, failed every live check with "no such table".

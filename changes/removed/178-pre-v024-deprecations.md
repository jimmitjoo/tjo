- **Breaking: `LoggingService.Error` and `LoggingService.Info` (#178)**,
  deprecated in v0.16.0. The two `*log.Logger` fields only wrapped
  `Logging.Logger` since then.
  **Upgrading:** `app.Logging.Error.Println(msg, err)` becomes
  `app.Logging.Logger.Error(msg, map[string]interface{}{"error": err.Error()})`,
  and `app.Logging.Info.Printf(...)` becomes `app.Logging.Logger.Infof(...)`.
  Code that needs a `*log.Logger`, such as `http.Server.ErrorLog`, takes
  `app.Logging.ErrorLog()`. `tjo upgrade` names each place that still uses
  the fields.
- **Breaking: `jobs.ManagerConfig.EnablePersistence` and
  `(*jobs.JobManager).SetPersistence` (#178)**, deprecated in v0.15.0. They
  copied an in-memory queue to a `background_jobs` table every five minutes
  and never read it back, so a restart lost the jobs all the same. Only SQLite
  could create that table.
  **Upgrading:** with a database configured, `tjo.New` already uses
  `jobs.SQLQueue`, where the table is the queue: drop the calls. A
  `JobManager` you build yourself gets the same with
  `ManagerConfig.NewQueue` returning `jobs.NewSQLQueue(...)`. The old
  `background_jobs` table is no longer written and can be dropped. `tjo
  upgrade` names each place that still uses them.

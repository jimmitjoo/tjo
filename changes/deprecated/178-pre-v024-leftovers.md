- **`jobs.JobPersistence`, `jobs.ManagerConfig.PersistenceInterval` and
  `config.JobsConfig.EnablePersistence` (#178).** They belonged to the table
  copy that v0.24.0 removes, and do nothing now. They are removed in v0.25.0.
  **Upgrading:** drop them. `JOB_ENABLE_PERSISTENCE`, which fills the config
  field, has been ignored since v0.15.0 and still logs a warning when set;
  new projects' `docker-compose` files no longer set it.

### Added
- **The access line names the record a request touched**: next to the route template (`http.route`, e.g.
  `/meteringpoint/{pid}/update/{mid}`) it now writes the values of the path variables as the object
  `http.route_params`, e.g. `{"pid": "<participant id>", "mid": "AT00…"}`. So a support question such as "who changed
  this metering point and when" can be answered from the log by participant or metering point. Only id-shaped values
  are written (letters, digits, `.`, `_`, `:`, `-`, at most 64 characters); anything else in an id's place is left
  out. A metering point number counts as an id (logging decision of 2026-11-02). Still never logged: the raw path (only the template and the id values),
  query values, request bodies, and anything about the user (no user id, e-mail, name, user agent or IP).

### Added (contract with eegfaktura-admin)
- **Bulk change: member number with leading zeros** (platform#318): the rule "Mitgliedsnummer übernehmen" (`COPY`) takes
  the optional `padLength` (2–10). A member number of digits only gets leading zeros up to that length (`1` with
  prefix `MIT` and `padLength` 4 → `MIT0001`); a longer number stays as it is. A number with other characters than
  digits is taken as stored and the hit gets the new hint `H11`. A `padLength` other than 0 (not given) on any other
  action, or outside 2–10, is refused (400, 6100). Without `padLength` nothing changes.

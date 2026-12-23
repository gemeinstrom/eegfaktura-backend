### Fixed
- **A mail the backend stopped waiting for is no longer reported as "very likely delivered"**: when the mail server did
  not answer within the backend's time limit, the notice (code `W_MAIL_UNCONFIRMED`, unchanged) now reads "Der
  Mailserver hat nicht rechtzeitig geantwortet. Ob die Mail verschickt wurde, ist unklar – bitte beim Empfänger
  nachfragen und sie nur erneut senden, wenn sie nicht angekommen ist." The text "… es ist nichts zu tun" stays for the
  case the mail server itself answers "unconfirmed" (202). On 15./16.12.2026, during a slow phase of the SMTP relay,
  about 26 mails were not sent although the notice said they were probably sent. The test mail of the mail templates
  (504) answers with the matching text.
- **The backend waits 60 s instead of 30 s for the mail server**, enough for one SMTP step of the xp-connector to hit
  its read timeout (connect 10 s, 20 s per reply), so in a case like 16.12. it gets the server's verdict ("not sent" or
  "unconfirmed") instead of giving up first. A relay slow on every step can still take longer; that is reported as
  unclear. A queued EDA mail can now take up to 65 s; the HTTP timeouts of the test mail (backend 180 s, ingress 175 s)
  are long enough.

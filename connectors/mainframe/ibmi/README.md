# Turgon on IBM i: the data queue dispatcher

The `mainframe` connector's `dtaq` transport calls IBM i programs through two data queues. On the
IBM i, `TURGONDSP` reads Turgon's requests and calls the programs; `TURGONSET` creates the queues
and submits it.

```
CRTBNDRPG PGM(TURGON/TURGONDSP) SRCSTMF('/home/turgon/TURGONDSP.RPGLE') TGTCCSID(*JOB)
CRTBNDCL  PGM(TURGON/TURGONSET) SRCSTMF('/home/turgon/TURGONSET.CLLE')
CALL TURGON/TURGONSET PARM('TURGON' '2')
```

A request is one entry on `REQ`, in the connection's code page:

| Bytes | What |
|---|---|
| 1-16 | correlation ID, the reply's key |
| 17-26 | program name, padded with blanks |
| 27-40 | deadline, UTC, `YYYYMMDDHHMMSS` |
| 41- | the record, as the program's copybook lays it out |

For each request the dispatcher:

- drops it without calling the program if its deadline has passed, by more than 30 seconds for
  the clocks' skew (it reads UTC from the system's clock and time zone, whatever the job's; keep
  the IBM i and Turgon's hosts on NTP): Turgon stopped waiting, and its retry carries the same key
  field, so the program finds whatever a late call did;
- otherwise calls the program with the record as its one parameter, and writes the record as the
  program left it to `RPY` under the correlation ID;
- if the call fails (no such program, or an exception in it), writes `TURGONERR ` and the message
  instead. Turgon refuses the write when the program does not exist and retries it otherwise.
  `TURGONSET` submits the dispatchers with `INQMSGRPY(*DFT)`, so an exception in a program
  answers with its default reply instead of holding the job for the operator, and empties `RPY`
  of replies nobody waits for any more.

So a program called through Turgon takes one parameter, its record, and answers in it: the
reply's copybook cannot be longer than the request's (the connector refuses such a connection).
The job runs with the library list of the job that submitted it. `SNDDTAQ DTAQ(TURGON/REQ)
LEN(40) DATA('*END')` ends one dispatcher; more dispatchers (`JOBS`) serve requests side by side.

`connectors/mainframe-fake` tests the transport against a dispatcher written in Java that
follows the same rules (`ReferenceDispatcher`), over in-memory data queues. The RPG itself is not
compiled in CI: there is no IBM i there.

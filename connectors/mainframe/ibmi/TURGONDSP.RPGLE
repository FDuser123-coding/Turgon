**free
// TURGONDSP: Turgon's dispatcher on IBM i (connectors/mainframe, transport
// dtaq). It reads Turgon's requests from a data queue, calls the program
// each names with the record as its one parameter, and answers on a keyed
// data queue under the request's correlation ID.
//
// A request, in the job's CCSID:
//    1-16   correlation ID (the reply's key)
//   17-26   program name
//   27-40   deadline, UTC, YYYYMMDDHHMMSS
//   41-     the record
// A request past its deadline is dropped, its program not called: Turgon
// stopped waiting for it, and its retry carries the same key field, so the
// program finds what a late call did anyway. A call that fails (no such
// program, or an exception in it) answers "TURGONERR " and the message.
//
// Parameters: the library, request queue and reply queue (as created by
// TURGONSET), and the library list programs are found in is the job's.
// End it with: SNDDTAQ DTAQ(lib/REQ) LEN(40) DATA('*END') or ENDJOB.
//
// Compile: CRTBNDRPG PGM(TURGON/TURGONDSP) SRCSTMF('TURGONDSP.RPGLE')
//          DBGVIEW(*SOURCE) TGTCCSID(*JOB)

ctl-opt main(dispatch) dftactgrp(*no) actgrp(*new) option(*srcstmt);

dcl-ds pgmStatus psds qualified;
  status   zoned(5:0) pos(11);
  message  char(7) pos(40);
end-ds;

dcl-c MAXREC 64000;               // the request queue's MAXLEN, less 40
dcl-c HEADER 40;

dcl-pr QRCVDTAQ extpgm('QRCVDTAQ');
  queue     char(10) const;
  library   char(10) const;
  length    packed(5:0);
  data      char(64040) options(*varsize);
  wait      packed(5:0) const;
end-pr;

dcl-pr QSNDDTAQ extpgm('QSNDDTAQ');
  queue     char(10) const;
  library   char(10) const;
  length    packed(5:0) const;
  data      char(64000) const options(*varsize);
  keyLength packed(3:0) const;
  key       char(16) const;
end-pr;

// The program a request names, called by name with the record.
dcl-pr callProgram extpgm(target);
  record    char(64000) options(*varsize);
end-pr;
dcl-s target char(10);

dcl-proc dispatch;
  dcl-pi *n;
    library  char(10) const;
    reqQueue char(10) const;
    rpyQueue char(10) const;
  end-pi;

  dcl-s entry   char(64040);
  dcl-s length  packed(5:0);
  dcl-s key     char(16);
  dcl-s record  char(64000);
  dcl-s recLen  int(10);
  dcl-s message varchar(200);

  dow *on;
    // Wait for a request (no time limit).
    QRCVDTAQ(reqQueue: library: length: entry: -1);
    if length >= 4 and %subst(entry: 1: 4) = '*END';
      leave;
    endif;
    if length < HEADER;
      iter; // not a request: Turgon never sends one this short
    endif;

    key = %subst(entry: 1: 16);
    target = %subst(entry: 17: 10);
    recLen = length - HEADER;
    if pastDeadline(%subst(entry: 27: 14));
      iter;
    endif;

    record = %subst(entry: HEADER + 1: recLen);
    monitor;
      callProgram(record);
      // The record as the program left it, the request's length.
      QSNDDTAQ(rpyQueue: library: recLen: %subst(record: 1: recLen): 16: key);
    on-error;
      message = 'TURGONERR ' + %trim(target) + ' ended in ' + programStatus();
      QSNDDTAQ(rpyQueue: library: %len(message): message: 16: key);
    endmon;
  enddo;
end-proc;

// pastDeadline: whether the UTC deadline YYYYMMDDHHMMSS has passed, with
// GRACE seconds for the two clocks' skew (keep both on NTP).
dcl-c GRACE 30;

dcl-proc pastDeadline;
  dcl-pi *n ind;
    deadline char(14) const;
  end-pi;
  dcl-s due timestamp;
  monitor;
    due = %timestamp(deadline: *iso0);
  on-error;
    return *off; // a deadline it cannot read: call the program
  endmon;
  return utcNow() > due + %seconds(GRACE);
end-proc;

// utcNow: the current time in UTC, from the system's clock and time zone
// (QWCCVTDT), whatever the job's own time zone is.
dcl-proc utcNow;
  dcl-pi *n timestamp end-pi;
  dcl-pr QWCCVTDT extpgm('QWCCVTDT');
    inFormat   char(10) const;
    inValue    char(17) const;
    outFormat  char(10) const;
    outValue   char(17);
    error      char(16);
    inZone     char(10) const;
    outZone    char(10) const;
    zoneInfo   char(1);
    zoneInfoLen int(10) const;
    precision  char(1) const;
  end-pr;
  dcl-s out char(17);
  dcl-s err char(16) inz(*allx'00');
  dcl-s info char(1);
  // *CURRENT in the system's zone (*SYS) to *YYMD (YYYYMMDDHHMMSSmmm) in UTC.
  QWCCVTDT('*CURRENT': ' ': '*YYMD': out: err: '*SYS': '*UTC': info: 0: '0');
  return %timestamp(%subst(out: 1: 14): *iso0);
end-proc;

// programStatus: the exception that ended the call, from the PSDS
// (declared globally: a subprocedure cannot declare one).
dcl-proc programStatus;
  dcl-pi *n varchar(80) end-pi;
  return %trim(pgmStatus.message) + ' (status ' + %char(pgmStatus.status) + ')';
end-proc;

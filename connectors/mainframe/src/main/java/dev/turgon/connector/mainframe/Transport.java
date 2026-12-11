package dev.turgon.connector.mainframe;

import java.time.Duration;

/**
 * Calls a program on the mainframe with a record and returns the record it
 * answers: a CICS program's COMMAREA through IBM MQ's DPL bridge, or an IBM
 * i program through a pair of data queues.
 */
public interface Transport extends AutoCloseable {
    byte[] call(String program, byte[] record, Duration timeout) throws Exception;

    /** A short description of where calls go, for checks. */
    String describe();

    @Override
    default void close() throws Exception {}

    /**
     * No reply came in time. The connection itself is fine (other calls
     * share it), so it is kept; the write is retried.
     */
    final class NoReply extends java.io.IOException {
        public NoReply(String message) {
            super(message);
        }
    }

    /** The program did not run to its end; the connection is fine. Retried. */
    final class ProgramFailed extends java.io.IOException {
        public ProgramFailed(String message) {
            super(message);
        }
    }
}

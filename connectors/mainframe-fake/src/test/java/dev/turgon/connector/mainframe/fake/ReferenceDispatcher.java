package dev.turgon.connector.mainframe.fake;

import com.ibm.as400.access.Queues;
import dev.turgon.connector.mainframe.DataQueueProvider;
import java.nio.charset.Charset;
import java.time.Instant;
import java.util.Arrays;
import java.util.Map;
import java.util.concurrent.TimeUnit;
import java.util.function.UnaryOperator;

/**
 * The rules connectors/mainframe/ibmi/TURGONDSP.RPGLE follows, in Java, over
 * the in-memory data queues: read a request, drop it past its deadline,
 * call its program with the record, answer the record it left (the
 * request's length) under the key, or TURGONERR and the message. The RPG
 * allows 30 seconds of clock skew past the deadline; this one, in the same
 * process as the caller, none.
 */
final class ReferenceDispatcher implements AutoCloseable {
    private final Thread thread;
    private volatile boolean stop;

    ReferenceDispatcher(String reqPath, String rpyPath, Charset cs, Map<String, UnaryOperator<byte[]>> programs) {
        thread = new Thread(() -> {
            while (!stop) {
                byte[] entry;
                try {
                    entry = Queues.fifo(reqPath).poll(50, TimeUnit.MILLISECONDS);
                } catch (InterruptedException e) {
                    return;
                }
                if (entry == null || entry.length < DataQueueProvider.HEADER) {
                    continue;
                }
                byte[] key = Arrays.copyOfRange(entry, 0, 16);
                String program = new String(entry, 16, 10, cs).strip();
                Instant due = DataQueueProvider.DEADLINE.parse(new String(entry, 26, 14, cs), Instant::from);
                if (Instant.now().isAfter(due)) {
                    continue; // nobody waits for it any more
                }
                byte[] record = Arrays.copyOfRange(entry, DataQueueProvider.HEADER, entry.length);
                byte[] reply;
                UnaryOperator<byte[]> p = programs.get(program);
                try {
                    if (p == null) {
                        throw new IllegalStateException("CPD0170: program " + program + " not found");
                    }
                    reply = Arrays.copyOf(p.apply(record), record.length);
                } catch (RuntimeException e) {
                    reply = (DataQueueProvider.ERROR + program + " ended in " + e.getMessage()).getBytes(cs);
                }
                Queues.keyed(rpyPath, key).add(reply);
            }
        }, "turgondsp");
        thread.setDaemon(true);
        thread.start();
    }

    @Override
    public void close() throws InterruptedException {
        stop = true;
        thread.join();
    }
}

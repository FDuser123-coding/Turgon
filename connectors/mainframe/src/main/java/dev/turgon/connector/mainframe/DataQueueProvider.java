package dev.turgon.connector.mainframe;

import java.nio.charset.Charset;
import java.time.Duration;
import java.time.Instant;
import java.time.ZoneOffset;
import java.time.format.DateTimeFormatter;
import java.util.Arrays;
import java.util.Map;
import java.util.UUID;

/**
 * IBM i through a pair of data queues, with IBM Toolbox for Java (JT400;
 * mount jt400.jar into the sidecar's class path). A call writes one entry
 * to the request queue, all in the connection's code page:
 * <pre>
 *   1-16   correlation ID (the reply's key)
 *  17-26   program name, padded with blanks
 *  27-40   deadline, UTC, YYYYMMDDHHMMSS: after it nobody waits for the reply
 *  41-     the record
 * </pre>
 * A dispatcher job on the IBM i (connectors/mainframe/ibmi/TURGONDSP.RPGLE)
 * reads the queue, drops a request past its deadline without calling its
 * program, calls the program with the record as its parameter, and writes
 * the record as the program left it to the keyed reply queue under the
 * correlation ID. When the call fails (the program is missing, or ends in
 * an exception) it writes "TURGONERR " and the message instead.
 */
public final class DataQueueProvider implements TransportProvider {
    static final String AS400 = "com.ibm.as400.access.AS400";
    /** The request's deadline: UTC, to the second. */
    public static final DateTimeFormatter DEADLINE = DateTimeFormatter.ofPattern("yyyyMMddHHmmss").withZone(ZoneOffset.UTC);
    /** A reply saying the call failed: this, then the message. */
    public static final String ERROR = "TURGONERR ";
    /** Bytes before the record in a request: key, program, deadline. */
    public static final int HEADER = 16 + 10 + 14;

    @Override
    public String name() {
        return "dtaq";
    }

    @Override
    public boolean available() {
        return Reflect.present(AS400);
    }

    @Override
    public String unavailableFix() {
        return "mount IBM Toolbox for Java (jt400.jar, net.sf.jt400) into the sidecar's lib directory";
    }

    @Override
    public Transport open(MainframeConfig cfg, String secret) throws Exception {
        Map<String, String> q = cfg.dtaq();
        String[] up = secret == null ? new String[] {"", ""} : secret.split(":", 2);
        Object system = Reflect.create(AS400, new Class<?>[] {String.class, String.class, String.class}, q.get("system"), up[0],
                up.length > 1 ? up[1] : "");
        String lib = "/QSYS.LIB/" + q.get("library") + ".LIB/";
        Class<?> as400 = Class.forName(AS400);
        Object req = Reflect.create("com.ibm.as400.access.DataQueue", new Class<?>[] {as400, String.class}, system, lib + q.get("requestQueue") + ".DTAQ");
        Object rep = Reflect.create("com.ibm.as400.access.KeyedDataQueue", new Class<?>[] {as400, String.class}, system, lib + q.get("replyQueue") + ".DTAQ");
        Charset cs = Charset.forName(cfg.encoding());
        return new Transport() {
            @Override
            public byte[] call(String program, byte[] record, Duration timeout) throws Exception {
                byte[] key = UUID.randomUUID().toString().replace("-", "").substring(0, 16).toUpperCase().getBytes(cs);
                byte[] name = Arrays.copyOf(String.format("%-10s", program).getBytes(cs), 10);
                byte[] deadline = DEADLINE.format(Instant.now().plus(timeout)).getBytes(cs);
                Reflect.call(req, "write", (Object) JmsMqProvider.concat(JmsMqProvider.concat(JmsMqProvider.concat(key, name), deadline), record));
                Object entry = Reflect.call(rep, "read", key, (int) timeout.toSeconds(), "EQ");
                if (entry == null) {
                    // A reply arriving now would stay under its key: clear it.
                    try {
                        Reflect.call(rep, "clear", (Object) key);
                    } catch (Exception ignored) {
                        // best effort: the timeout is what the caller needs to know
                    }
                    throw new java.io.IOException("no reply from " + program + " within " + timeout.toSeconds() + "s on " + q.get("replyQueue"));
                }
                byte[] data = (byte[]) Reflect.call(entry, "getData");
                byte[] err = ERROR.getBytes(cs);
                if (data.length >= err.length && Arrays.equals(Arrays.copyOf(data, err.length), err)) {
                    // The program did not run to its end: retried, and its
                    // key field lets it find what it did before.
                    throw new java.io.IOException(program + " failed on " + q.get("system") + ": " + new String(data, err.length, data.length - err.length, cs).strip());
                }
                return data;
            }

            @Override
            public String describe() {
                return q.get("library") + "/" + q.get("requestQueue") + " on " + q.get("system");
            }

            @Override
            public void close() throws Exception {
                Reflect.call(system, "disconnectAllServices");
            }
        };
    }
}

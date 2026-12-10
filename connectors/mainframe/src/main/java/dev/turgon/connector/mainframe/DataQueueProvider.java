package dev.turgon.connector.mainframe;

import java.nio.charset.Charset;
import java.time.Duration;
import java.util.Arrays;
import java.util.Map;
import java.util.UUID;

/**
 * IBM i through a pair of data queues, with IBM Toolbox for Java (JT400;
 * mount jt400.jar into the sidecar's class path). A call writes one entry
 * to the request queue: a 16-byte correlation ID, the program name in 10
 * characters, then the record. A dispatcher on the IBM i (a CL or RPG
 * program reading the queue with QRCVDTAQ) calls the program with the
 * record as its parameter and writes the record it answers to the keyed
 * reply queue, under the correlation ID as the key; the call waits for it.
 */
public final class DataQueueProvider implements TransportProvider {
    static final String AS400 = "com.ibm.as400.access.AS400";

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
                Reflect.call(req, "write", (Object) JmsMqProvider.concat(JmsMqProvider.concat(key, name), record));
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
                return (byte[]) Reflect.call(entry, "getData");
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

package dev.turgon.connector.mainframe;

import java.nio.charset.Charset;
import java.time.Duration;
import java.util.Arrays;
import java.util.Map;

/**
 * z/OS through IBM MQ classes for JMS (the jar is IBM's; mount it into the
 * sidecar's class path). A call puts one BytesMessage on the request queue,
 * the CICS DPL bridge's (the program name in 8 characters, then the
 * COMMAREA) or an IMS OTMA bridge's, with the reply queue as JMSReplyTo, and
 * waits for the reply whose correlation ID is the request's message ID, as
 * both bridges answer.
 */
public final class JmsMqProvider implements TransportProvider {
    static final String[] FACTORIES = {"com.ibm.mq.jakarta.jms.MQConnectionFactory", "com.ibm.mq.jms.MQConnectionFactory"};

    @Override
    public String name() {
        return "mq";
    }

    @Override
    public boolean available() {
        return Reflect.present(FACTORIES);
    }

    @Override
    public String unavailableFix() {
        return "mount IBM MQ classes for Jakarta Messaging (com.ibm.mq.jakarta.client) into the sidecar's lib directory";
    }

    @Override
    public Transport open(MainframeConfig cfg, String secret) throws Exception {
        Map<String, String> mq = cfg.mq();
        String cls = Reflect.present(FACTORIES[0]) ? FACTORIES[0] : FACTORIES[1];
        Object factory = Class.forName(cls).getConstructor().newInstance();
        Reflect.call(factory, "setHostName", mq.get("host"));
        Reflect.call(factory, "setPort", Integer.parseInt(mq.getOrDefault("port", "1414")));
        Reflect.call(factory, "setChannel", mq.get("channel"));
        Reflect.call(factory, "setQueueManager", mq.get("queueManager"));
        Reflect.call(factory, "setTransportType", 1); // client
        String[] up = secret == null ? new String[] {"", ""} : secret.split(":", 2);
        Object conn = Reflect.call(factory, "createConnection", up[0], up.length > 1 ? up[1] : "");
        try {
            return open(cfg, mq, conn);
        } catch (Exception e) {
            Reflect.call(conn, "close"); // a half-opened connection is not left behind
            throw e;
        }
    }

    private Transport open(MainframeConfig cfg, Map<String, String> mq, Object conn) throws Exception {
        Reflect.call(conn, "start");
        Object session = Reflect.call(conn, "createSession", false, 1); // AUTO_ACKNOWLEDGE
        // targetClient=1: plain MQ messages, no JMS header (the bridges read the body).
        Object req = Reflect.call(session, "createQueue", "queue:///" + mq.get("requestQueue") + "?targetClient=1");
        Object rep = Reflect.call(session, "createQueue", "queue:///" + mq.get("replyQueue") + "?targetClient=1");
        Object producer = Reflect.call(session, "createProducer", req);
        Charset cs = Charset.forName(cfg.encoding());
        String where = mq.get("queueManager") + " " + mq.get("requestQueue") + " at " + mq.get("host");
        return new Transport() {
            @Override
            public synchronized byte[] call(String program, byte[] record, Duration timeout) throws Exception {
                Object msg = Reflect.call(session, "createBytesMessage");
                byte[] name = Arrays.copyOf(String.format("%-8s", program).getBytes(cs), 8);
                Reflect.call(msg, "writeBytes", (Object) concat(name, record));
                Reflect.call(msg, "setJMSReplyTo", rep);
                // A request nobody waits for any more expires instead of
                // running late; the bridge gives its reply the same expiry,
                // so a late reply does not stay on the reply queue.
                Reflect.call(producer, "setTimeToLive", timeout.toMillis());
                Reflect.call(producer, "send", msg);
                String id = (String) Reflect.call(msg, "getJMSMessageID");
                Object consumer = Reflect.call(session, "createConsumer", rep, "JMSCorrelationID='" + id + "'");
                try {
                    Object reply = Reflect.call(consumer, "receive", timeout.toMillis());
                    if (reply == null) {
                        throw new java.io.IOException("no reply from " + program + " within " + timeout.toSeconds() + "s on " + mq.get("replyQueue"));
                    }
                    long len = (Long) Reflect.call(reply, "getBodyLength");
                    byte[] body = new byte[(int) len];
                    Reflect.call(reply, "readBytes", (Object) body);
                    return body;
                } finally {
                    Reflect.call(consumer, "close");
                }
            }

            @Override
            public String describe() {
                return where;
            }

            @Override
            public void close() throws Exception {
                Reflect.call(conn, "close");
            }
        };
    }

    static byte[] concat(byte[] a, byte[] b) {
        byte[] out = Arrays.copyOf(a, a.length + b.length);
        System.arraycopy(b, 0, out, a.length, b.length);
        return out;
    }
}

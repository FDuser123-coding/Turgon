package dev.turgon.connector.sapecc.fake;

import dev.turgon.connector.sapecc.EccConfig;
import dev.turgon.connector.sapecc.IdocReceiver;
import dev.turgon.connector.sapecc.Rfc;
import dev.turgon.connector.sapecc.RfcProvider;
import dev.turgon.connector.sdk.EndpointConfig;

/**
 * RFC to an in-memory ECC ({@link FakeEcc}), one per destination host. For demos, with
 * TURGON_FAKE_ECC_COMMANDS naming a file, the systems follow the lines appended to it:
 * "reject &lt;order&gt;" rejects every item of an order and "delete &lt;order&gt;" deletes it, as a
 * person would in VA02.
 */
public final class FakeRfcProvider implements RfcProvider {
    private static final java.util.concurrent.atomic.AtomicBoolean COMMANDS = new java.util.concurrent.atomic.AtomicBoolean();

    /** Follows the demo's command file, once per process. */
    private static void followCommands(String host) {
        String file = System.getenv("TURGON_FAKE_ECC_COMMANDS");
        if (file == null || file.isEmpty() || !COMMANDS.compareAndSet(false, true)) {
            return;
        }
        Thread t = new Thread(() -> {
            try (var in = new java.io.RandomAccessFile(file, "r")) {
                while (true) {
                    String line = in.readLine();
                    if (line == null) {
                        Thread.sleep(200);
                        continue;
                    }
                    String[] f = line.trim().split("\\s+");
                    FakeEcc ecc = FakeEcc.system(host);
                    boolean ok = f.length == 2 && switch (f[0]) {
                        case "reject" -> ecc.rejectOrder(f[1], "DEMO");
                        case "delete" -> ecc.deleteOrder(f[1], "DEMO");
                        default -> false;
                    };
                    System.err.println("fake ECC: " + line.trim() + (ok ? "" : " (no such order, or usage: reject|delete <order>)"));
                }
            } catch (Exception e) {
                System.err.println("fake ECC: commands: " + e);
            }
        }, "fake-ecc-commands");
        t.setDaemon(true);
        t.start();
    }
    @Override
    public String name() {
        return "fake";
    }

    @Override
    public boolean available() {
        return true;
    }

    @Override
    public String unavailableFix() {
        return "";
    }

    @Override
    public Rfc open(EndpointConfig endpoint, EccConfig config) {
        String host = config.destination().getOrDefault("jco.client.ashost", "fake");
        followCommands(host);
        return new FakeEcc.Connection(FakeEcc.system(host), config.destination().getOrDefault("jco.client.user", ""));
    }

    @Override
    public AutoCloseable serve(EndpointConfig endpoint, EccConfig config, Rfc rfc, IdocReceiver receiver) {
        String host = config.destination().getOrDefault("jco.client.ashost", "fake");
        return FakeEcc.system(host).register(config.server().getOrDefault("jco.server.progid", "TURGON"), receiver);
    }
}

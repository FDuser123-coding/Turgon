package dev.turgon.connector.mainframe.fake;

import com.fasterxml.jackson.databind.node.ObjectNode;
import dev.turgon.connector.mainframe.MainframeConfig;
import dev.turgon.connector.mainframe.Transport;
import dev.turgon.connector.mainframe.TransportProvider;
import java.time.Duration;

/**
 * Transport "fake": calls run {@link FakeMainframe#SHARED}'s programs in
 * process, on records decoded and encoded with the endpoint's own
 * copybooks, as they would travel. With TURGON_MAINFRAME_TRANSPORT=fake in
 * the sidecar's environment, a demo runs a production connection (mq or
 * dtaq) on it unchanged.
 */
public final class FakeTransportProvider implements TransportProvider {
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
    public Transport open(MainframeConfig cfg, String secret) {
        return new Transport() {
            @Override
            public byte[] call(String program, byte[] record, Duration timeout) throws Exception {
                for (MainframeConfig.Program p : cfg.programs().values()) {
                    if (p.program().equals(program)) {
                        if (record.length != p.request().length()) {
                            throw new IllegalStateException(program + " takes " + p.request().length() + " bytes, not " + record.length);
                        }
                        ObjectNode rec = p.request().decode(record);
                        FakeMainframe.SHARED.run(program, rec);
                        return p.reply().encode(rec);
                    }
                }
                throw new IllegalStateException("no program " + program);
            }

            @Override
            public String describe() {
                return "the fake mainframe (" + cfg.encoding() + ")";
            }
        };
    }
}

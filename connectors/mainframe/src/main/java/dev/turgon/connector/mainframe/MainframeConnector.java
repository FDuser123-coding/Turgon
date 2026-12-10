package dev.turgon.connector.mainframe;

import dev.turgon.connector.sdk.Capability;
import dev.turgon.connector.sdk.Connector;
import dev.turgon.connector.sdk.Endpoint;
import dev.turgon.connector.sdk.EndpointConfig;
import java.util.EnumSet;
import java.util.Set;

/**
 * Mainframe programs (examples/connectors/mainframe.yaml): CICS and IMS
 * programs on z/OS through IBM MQ, and IBM i programs through data
 * queues, called with records their COBOL copybooks describe. Changes on
 * IBM i and Db2 for z/OS tables are read by change capture (the debezium
 * connector).
 */
public final class MainframeConnector implements Connector {
    public static final String NAME = "mainframe";
    public static final String VERSION = "0.1.0";

    @Override
    public String name() {
        return NAME;
    }

    @Override
    public String version() {
        return VERSION;
    }

    @Override
    public Set<Capability> capabilities() {
        return EnumSet.of(Capability.SIMULATE, Capability.READ, Capability.CHECK);
    }

    @Override
    public Endpoint bind(EndpointConfig endpoint) throws Exception {
        return new MainframeEndpoint(MainframeConfig.from(endpoint), endpoint.secret());
    }
}

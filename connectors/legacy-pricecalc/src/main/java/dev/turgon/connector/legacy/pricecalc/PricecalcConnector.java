package dev.turgon.connector.legacy.pricecalc;

import dev.turgon.connector.sdk.Capability;
import dev.turgon.connector.sdk.Connector;
import dev.turgon.connector.sdk.Endpoint;
import dev.turgon.connector.sdk.EndpointConfig;
import java.util.EnumSet;
import java.util.Set;

/** PRICECALC's logic (cobol/PRICECALC.cbl), translated to run in the connector. */
public final class PricecalcConnector implements Connector {
    public static final String NAME = "legacy-pricecalc";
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
        return EnumSet.of(Capability.SIMULATE, Capability.CHECK);
    }

    @Override
    public Endpoint bind(EndpointConfig endpoint) throws Exception {
        return new PricecalcEndpoint();
    }
}

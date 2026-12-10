package dev.turgon.connector.dynamicsax;

import dev.turgon.connector.sdk.Capability;
import dev.turgon.connector.sdk.Connector;
import dev.turgon.connector.sdk.Endpoint;
import dev.turgon.connector.sdk.EndpointConfig;
import java.util.EnumSet;
import java.util.Set;

/**
 * Microsoft Dynamics AX 2012 through AIF (examples/connectors/dynamics-ax.yaml):
 * create-sales-order through the standard SalesOrderService on an HTTP
 * adapter port, found again by the purchase order number on a retry, and
 * its compensation delete-sales-order. AX's own changes are read from its
 * SQL Server database by change capture (the debezium connector).
 */
public final class AxConnector implements Connector {
    public static final String NAME = "dynamics-ax";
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
        return EnumSet.of(Capability.SIMULATE, Capability.CONFIRM, Capability.CHECK);
    }

    @Override
    public Endpoint bind(EndpointConfig endpoint) throws Exception {
        AxConfig cfg = AxConfig.from(endpoint);
        return new AxEndpoint(cfg, new AifClient(cfg, endpoint.secret()));
    }
}

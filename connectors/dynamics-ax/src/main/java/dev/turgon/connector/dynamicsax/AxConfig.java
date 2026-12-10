package dev.turgon.connector.dynamicsax;

import com.fasterxml.jackson.databind.JsonNode;
import dev.turgon.connector.sdk.ConnectorException;
import dev.turgon.connector.sdk.EndpointConfig;
import java.net.URI;

/**
 * An endpoint's configuration (the connection's {@code config}):
 *
 * <pre>
 * url: https://ax.acme.local/MicrosoftDynamicsAXAif60/TurgonSales/xppservice.svc   # the HTTP adapter port
 * company: USMF          # the legal entity (CallContext Company)
 * salesUnit: ea          # unit of the lines (default ea)
 * timeoutSeconds: 60
 * </pre>
 *
 * The secret is "DOMAIN\\user:password" for Basic authentication on the
 * port's IIS site (HTTPS only), of a user allowed the port's operations.
 */
public record AxConfig(URI url, String company, String salesUnit, int timeoutSeconds) {

    public static AxConfig from(EndpointConfig e) throws ConnectorException.Invalid {
        JsonNode c = e.config();
        URI url;
        try {
            url = URI.create(c.path("url").asText(""));
            if (url.getScheme() == null || url.getHost() == null || !(url.getScheme().equals("https") || url.getScheme().equals("http"))) {
                throw new IllegalArgumentException();
            }
        } catch (IllegalArgumentException x) {
            throw new ConnectorException.Invalid("url must be the AIF HTTP port's address, such as https://ax.acme.local/MicrosoftDynamicsAXAif60/TurgonSales/xppservice.svc");
        }
        String company = c.path("company").asText("");
        if (!company.matches("[A-Za-z0-9]{1,4}")) {
            throw new ConnectorException.Invalid("company must be the legal entity's ID (up to 4 letters or digits, such as USMF)");
        }
        String unit = c.path("salesUnit").asText("ea");
        if (!unit.matches("[A-Za-z0-9]{1,10}")) {
            throw new ConnectorException.Invalid("salesUnit must be a unit ID (such as ea or pcs)");
        }
        int timeout = c.path("timeoutSeconds").asInt(60);
        if (timeout < 1 || timeout > 600) {
            throw new ConnectorException.Invalid("timeoutSeconds must be between 1 and 600");
        }
        return new AxConfig(url, company.toUpperCase(), unit, timeout);
    }
}

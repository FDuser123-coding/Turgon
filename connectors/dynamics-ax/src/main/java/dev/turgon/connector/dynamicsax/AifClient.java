package dev.turgon.connector.dynamicsax;

import dev.turgon.connector.sdk.ConnectorException;
import java.io.IOException;
import java.net.http.HttpClient;
import java.net.http.HttpRequest;
import java.net.http.HttpResponse;
import java.nio.charset.StandardCharsets;
import java.time.Duration;
import java.util.Base64;
import org.w3c.dom.Document;

/** Posts SOAP envelopes to an AIF HTTP port and reads its replies and faults. */
class AifClient {
    private final AxConfig cfg;
    private final String authorization;
    private final HttpClient http;

    AifClient(AxConfig cfg, String secret) throws ConnectorException.Invalid {
        if (secret == null || !secret.contains(":")) {
            throw new ConnectorException.Invalid("the secret must be \"DOMAIN\\\\user:password\"");
        }
        this.cfg = cfg;
        this.authorization = "Basic " + Base64.getEncoder().encodeToString(secret.getBytes(StandardCharsets.UTF_8));
        this.http = HttpClient.newBuilder().connectTimeout(Duration.ofSeconds(cfg.timeoutSeconds())).build();
    }

    /** Calls an action of the service; a SOAP fault becomes a rejection (a validation) or not-found. */
    Document call(String action, Document request) throws Exception {
        HttpRequest req = HttpRequest.newBuilder(cfg.url())
                .timeout(Duration.ofSeconds(cfg.timeoutSeconds()))
                .header("Content-Type", "text/xml; charset=utf-8")
                .header("SOAPAction", "\"" + Soap.SERVICES + "/SalesOrderService/" + action + "\"")
                .header("Authorization", authorization)
                .POST(HttpRequest.BodyPublishers.ofString(Soap.serialize(request)))
                .build();
        HttpResponse<byte[]> res = http.send(req, HttpResponse.BodyHandlers.ofByteArray());
        if (res.statusCode() == 401 || res.statusCode() == 403) {
            throw new ConnectorException.Unauthenticated("AX's AIF port refused the credentials (HTTP " + res.statusCode() + ")");
        }
        if (res.statusCode() >= 502 && res.statusCode() <= 504) {
            throw new IOException("AX's AIF port is unavailable (HTTP " + res.statusCode() + ")");
        }
        Document reply;
        try {
            reply = Soap.parse(res.body());
        } catch (Exception e) {
            throw new IOException("AX answered HTTP " + res.statusCode() + " without a SOAP envelope");
        }
        if (Soap.first(reply, "Fault") != null) {
            String msg = Soap.textOf(reply, "faultstring");
            // AIF lists its validation messages in the fault's detail (the infolog).
            StringBuilder log = new StringBuilder();
            for (var info : Soap.all(reply, "InfologMessage")) {
                if (!log.isEmpty()) {
                    log.append("; ");
                }
                log.append(Soap.textOf(info, "Message"));
            }
            if (log.isEmpty()) {
                // No validation messages: AOS busy, a deadlock, a timeout.
                // Retried, not refused.
                throw new IOException("AX: " + msg);
            }
            throw new ConnectorException.Rejected("AX: " + msg + ": " + log);
        }
        if (res.statusCode() != 200) {
            throw new IOException("AX answered HTTP " + res.statusCode());
        }
        return reply;
    }
}

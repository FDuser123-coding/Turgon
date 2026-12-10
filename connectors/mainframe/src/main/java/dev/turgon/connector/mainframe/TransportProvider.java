package dev.turgon.connector.mainframe;

/**
 * Opens transports. Providers are found with {@link java.util.ServiceLoader}:
 * {@code mq} (IBM MQ classes for JMS, when their jar is mounted) and
 * {@code dtaq} (IBM Toolbox for Java, JT400, when its jar is mounted) ship
 * with the connector; a test fake can be added to the class path.
 */
public interface TransportProvider {
    String name();

    /** Whether the provider can run here (its library is on the class path). */
    boolean available();

    /** What to do when it is not available. */
    String unavailableFix();

    Transport open(MainframeConfig config, String secret) throws Exception;
}

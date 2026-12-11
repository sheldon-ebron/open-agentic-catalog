/** Backstage backend configuration schema for the optional publication provider. */
export interface Config {
  catalog?: {
    providers?: {
      openAgenticCatalog?: {
        /** Stable ID used by the provider and scheduler. */
        id: string;
        /** Anonymous HTTPS source origin. */
        origin: string;
        /** Backstage namespace reserved for this provider. */
        namespace: string;
        /** Full Backstage Group or User reference. */
        owner: string;
        /** Integer seconds from 1 through 86400. */
        frequencySeconds: number;
        /** Integer seconds from 1 through 120. */
        timeoutSeconds: number;
      };
    };
  };
}

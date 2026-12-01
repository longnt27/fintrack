export interface Transaction {
    currency?: string;
  _id: string; // MongoDB ObjectId as string
  creator: string;
  amount: number;
  dateTime: Date; // ISO string
  type: "income" | "expense" | "transfer";
  sourceAccount?: string; // ObjectId as string
  destinationAccount?: string;
  category?: string;
  note: string;
  detail?: string;
  ingestion?: {
    eventType: string;
    predictedCategory?: string | null;
    predictedDetail: string;
    categoryConfidence: number;
    detailConfidence: number;
    needsReview: boolean;
  };
  lastUpdate: Date;
  isDeleted: boolean;
}


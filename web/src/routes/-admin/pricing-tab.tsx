import { useState, type FormEvent } from "react";
import { t, useLocale } from "@/lib/i18n";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from "@/components/ui/table";
import { adminFetch, type AdminTabContext, type PriceRow } from "./api";

export function PricingTab({
  token,
  prices,
  setError,
  setNotice,
  reload,
}: AdminTabContext & { prices: PriceRow[] }) {
  useLocale();
  const [priceModel, setPriceModel] = useState("");
  const [priceInput, setPriceInput] = useState("2.5");
  const [priceOutput, setPriceOutput] = useState("10");

  async function handleSavePricing(e: FormEvent) {
    e.preventDefault();
    setError("");
    setNotice("");
    const res = await adminFetch("/api/admin/pricing", token, {
      body: {
        model: priceModel.trim(),
        input_per_million: Number(priceInput),
        output_per_million: Number(priceOutput),
      },
    });
    if (!res.ok) {
      setError(t("Could not update pricing."));
      return;
    }
    setPriceModel("");
    setNotice(t("Pricing updated."));
    await reload();
  }

  return (
    <div>
      <form
        onSubmit={(e) => void handleSavePricing(e)}
        className="mb-4 flex flex-wrap gap-2"
      >
        <Input
          aria-label={t("Model")}
          placeholder={t("Model")}
          value={priceModel}
          onChange={(e) => setPriceModel(e.target.value)}
        />
        <Input
          aria-label={t("Input / 1M")}
          placeholder={t("Input / 1M")}
          value={priceInput}
          onChange={(e) => setPriceInput(e.target.value)}
        />
        <Input
          aria-label={t("Output / 1M")}
          placeholder={t("Output / 1M")}
          value={priceOutput}
          onChange={(e) => setPriceOutput(e.target.value)}
        />
        <Button type="submit">{t("Save pricing")}</Button>
      </form>
      <Table>
        <TableHeader>
          <TableRow>
            <TableHead>{t("Model")}</TableHead>
            <TableHead>{t("Version")}</TableHead>
            <TableHead>{t("Input / 1M")}</TableHead>
            <TableHead>{t("Output / 1M")}</TableHead>
          </TableRow>
        </TableHeader>
        <TableBody>
          {prices.map((p) => (
            <TableRow key={`${p.model}-${p.version}`}>
              <TableCell>{p.model}</TableCell>
              <TableCell>{p.version}</TableCell>
              <TableCell>{p.input_per_million}</TableCell>
              <TableCell>{p.output_per_million}</TableCell>
            </TableRow>
          ))}
        </TableBody>
      </Table>
    </div>
  );
}
